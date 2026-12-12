// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	api "github.com/wippyai/runtime/api/metrics"
	lru "github.com/wippyai/runtime/internal/cache"
)

var (
	// Pool for label key slices (most metrics have 1-3 labels)
	labelKeysPool = sync.Pool{
		New: func() any {
			s := make([]string, 0, 4)
			return &s
		},
	}
	// Pool for label value slices
	labelValsPool = sync.Pool{
		New: func() any {
			s := make([]string, 0, 4)
			return &s
		},
	}
	// Pool for strings.Builder used in metricKey
	builderPool = sync.Pool{
		New: func() any {
			return &strings.Builder{}
		},
	}
)

const defaultMaxCardinality = 1024

type seriesEntry struct {
	kind      api.MetricType
	observe   func(float64)
	setGauge  func(float64)
	deleteFn  func(lvs ...string) bool
	labelVals []string
}

type Exporter struct {
	registry       *prometheus.Registry
	counters       map[string]*prometheus.CounterVec
	gauges         map[string]*prometheus.GaugeVec
	histograms     map[string]*prometheus.HistogramVec
	series         *lru.Cache[string, *seriesEntry]
	maxCardinality int
	mu             sync.Mutex
}

type ExporterConfig struct {
	MaxCardinality int
}

func NewExporter() *Exporter {
	return NewExporterWithConfig(ExporterConfig{MaxCardinality: defaultMaxCardinality})
}

func NewExporterWithConfig(cfg ExporterConfig) *Exporter {
	if cfg.MaxCardinality <= 0 {
		cfg.MaxCardinality = defaultMaxCardinality
	}
	e := &Exporter{
		registry:       prometheus.NewRegistry(),
		counters:       make(map[string]*prometheus.CounterVec),
		gauges:         make(map[string]*prometheus.GaugeVec),
		histograms:     make(map[string]*prometheus.HistogramVec),
		maxCardinality: cfg.MaxCardinality,
	}
	e.series = lru.New[string, *seriesEntry](
		lru.WithCapacity(cfg.MaxCardinality),
		lru.WithOnEvict(func(_ string, entry *seriesEntry) {
			if entry != nil && entry.deleteFn != nil {
				entry.deleteFn(entry.labelVals...)
			}
		}),
	)
	return e
}

func (e *Exporter) Name() string {
	return "prometheus"
}

// record updates the child retained by its vector until this series is evicted.
func (s *seriesEntry) record(kind api.MetricType, value float64) error {
	if kind == api.TypeGauge && s.setGauge != nil {
		s.setGauge(value)
		return nil
	}
	if kind != s.kind {
		return errors.New("metric type conflicts with registered series")
	}
	s.observe(value)
	return nil
}

func (e *Exporter) Record(name string, typ api.MetricType, value float64, labels api.Labels) error {
	if typ == api.TypeCounter && (value < 0 || math.IsNaN(value) || math.IsInf(value, 0)) {
		return errors.New("counter delta must be finite and nonnegative")
	}
	labelNamesPtr := acquireSortedLabelKeys(labels)
	defer releaseLabelSlice(labelNamesPtr)
	labelValsPtr := acquireLabelVals(labels, labelNamesPtr)
	defer releaseLabelValsSlice(labelValsPtr)
	var names, vals []string
	if labelNamesPtr != nil {
		names = *labelNamesPtr
	}
	if labelValsPtr != nil {
		vals = *labelValsPtr
	}
	key := buildMetricKey(name, names)
	sig := buildSeriesSignature(key, vals)

	// Keep vector updates and eviction together. A rejected observation must
	// never evict a valid series or leave an unregistered vector in the cache.
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.series == nil {
		return lru.ErrCacheClosed
	}
	if entry, ok := e.series.Get(sig); ok {
		return entry.record(typ, value)
	}
	for _, v := range labels {
		if !utf8.ValidString(v) {
			return errors.New("invalid UTF-8 in metric label value")
		}
	}
	entry := &seriesEntry{kind: typ}
	switch typ {
	case api.TypeCounter:
		c := e.counters[key]
		if c == nil {
			c = prometheus.NewCounterVec(prometheus.CounterOpts{Name: name}, append([]string(nil), names...))
			if err := e.registry.Register(c); err != nil {
				return err
			}
			e.counters[key] = c
		}
		metric, err := c.GetMetricWithLabelValues(vals...)
		if err != nil {
			return err
		}
		entry.observe = metric.Add
		entry.deleteFn = c.DeleteLabelValues
	case api.TypeGauge, api.TypeGaugeAdd:
		g := e.gauges[key]
		if g == nil {
			g = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, append([]string(nil), names...))
			if err := e.registry.Register(g); err != nil {
				return err
			}
			e.gauges[key] = g
		}
		metric, err := g.GetMetricWithLabelValues(vals...)
		if err != nil {
			return err
		}
		entry.kind = api.TypeGaugeAdd
		entry.observe = metric.Add
		entry.setGauge = metric.Set
		entry.deleteFn = g.DeleteLabelValues
	case api.TypeHistogram:
		h := e.histograms[key]
		if h == nil {
			h = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Buckets: prometheus.DefBuckets}, append([]string(nil), names...))
			if err := e.registry.Register(h); err != nil {
				return err
			}
			e.histograms[key] = h
		}
		metric, err := h.GetMetricWithLabelValues(vals...)
		if err != nil {
			return err
		}
		entry.observe = metric.Observe
		entry.deleteFn = h.DeleteLabelValues
	default:
		return errors.New("unsupported metric type")
	}
	entry.labelVals = append([]string(nil), vals...)
	if err := e.series.Set(sig, entry); err != nil {
		entry.deleteFn(entry.labelVals...)
		return err
	}
	return entry.record(typ, value)
}

func (e *Exporter) Handler() http.Handler {
	return promhttp.HandlerFor(e.registry, promhttp.HandlerOpts{})
}

func (e *Exporter) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.series != nil {
		e.series.Close()
		e.series = nil
	}
	return nil
}

func acquireSortedLabelKeys(labels api.Labels) *[]string {
	if len(labels) == 0 {
		return nil
	}
	keys := labelKeysPool.Get().(*[]string)
	*keys = (*keys)[:0]
	for k := range labels {
		*keys = append(*keys, k)
	}
	sort.Strings(*keys)
	return keys
}

func acquireLabelVals(labels api.Labels, keys *[]string) *[]string {
	if keys == nil || len(*keys) == 0 {
		return nil
	}
	vals := labelValsPool.Get().(*[]string)
	*vals = (*vals)[:0]
	for _, k := range *keys {
		*vals = append(*vals, labels[k])
	}
	return vals
}

func releaseLabelSlice(s *[]string) {
	if s == nil {
		return
	}
	if cap(*s) <= 8 {
		*s = (*s)[:0]
		labelKeysPool.Put(s)
	}
}

func releaseLabelValsSlice(s *[]string) {
	if s == nil {
		return
	}
	if cap(*s) <= 8 {
		*s = (*s)[:0]
		labelValsPool.Put(s)
	}
}

// Escape delimiters inside components so distinct label tuples cannot
// share a cache entry (for example, ["a,b", "c"] and ["a", "b,c"]).
var keyEscaper = strings.NewReplacer("%", "%25", "{", "%7B", "}", "%7D", "|", "%7C", ",", "%2C")

func escapeKeyPart(s string) string {
	if !strings.ContainsAny(s, "%{}|,") {
		return s
	}
	return keyEscaper.Replace(s)
}

func buildMetricKey(name string, labelNames []string) string {
	name = escapeKeyPart(name)
	if len(labelNames) == 0 {
		return name
	}
	b := builderPool.Get().(*strings.Builder)
	b.Reset()
	b.WriteString(name)
	b.WriteByte('{')
	for i, ln := range labelNames {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(escapeKeyPart(ln))
	}
	b.WriteByte('}')
	key := b.String()
	builderPool.Put(b)
	return key
}

func buildSeriesSignature(metricKey string, labelVals []string) string {
	if len(labelVals) == 0 {
		return metricKey
	}
	b := builderPool.Get().(*strings.Builder)
	b.Reset()
	b.WriteString(metricKey)
	b.WriteByte('|')
	for i, v := range labelVals {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(escapeKeyPart(v))
	}
	sig := b.String()
	builderPool.Put(b)
	return sig
}
