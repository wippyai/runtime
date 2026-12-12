// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"encoding/binary"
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
	// Pool for strings.Builder used in metricKey
	builderPool = sync.Pool{
		New: func() any {
			return &strings.Builder{}
		},
	}
)

const defaultMaxCardinality = 1024

type seriesKey struct {
	name   string
	labels string
}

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
	series         *lru.Cache[seriesKey, *seriesEntry]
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
	e.series = lru.New[seriesKey, *seriesEntry](
		lru.WithCapacity(cfg.MaxCardinality),
		lru.WithOnEvict(func(_ seriesKey, entry *seriesEntry) {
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
	var names []string
	sig := seriesKey{name: name}
	if len(labels) != 0 {
		labelNamesPtr := acquireSortedLabelKeys(labels)
		defer releaseLabelSlice(labelNamesPtr)
		names = *labelNamesPtr
		sig.labels = encodeLabels(names, labels)
	}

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
	key := buildMetricKey(name, names)
	vals := make([]string, len(names))
	for i, name := range names {
		vals[i] = labels[name]
	}
	entry := &seriesEntry{kind: typ, labelVals: vals}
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

func releaseLabelSlice(s *[]string) {
	if s == nil {
		return
	}
	if cap(*s) <= 8 {
		clear(*s)
		*s = (*s)[:0]
		labelKeysPool.Put(s)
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

// Length prefixes distinguish every name/value pair, including empty strings
// and labels containing separators. The usual short labels need one byte each.
func encodeLabels(names []string, labels api.Labels) string {
	var b strings.Builder
	size := 0
	for _, name := range names {
		size += len(name) + len(labels[name]) + 2
	}
	b.Grow(size)
	var prefix [binary.MaxVarintLen64]byte
	for _, name := range names {
		for _, part := range [...]string{name, labels[name]} {
			n := binary.PutUvarint(prefix[:], uint64(len(part)))
			b.Write(prefix[:n])
			b.WriteString(part)
		}
	}
	return b.String()
}
