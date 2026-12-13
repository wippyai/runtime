// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
)

const defaultMaxCardinality = 1024

type seriesKey struct {
	family *metricFamily
	labels string
}

type metricFamily struct {
	vector *prometheus.MetricVec
	kind   api.MetricType
	names  []string
}

type seriesEntry struct {
	metric    prometheus.Metric
	labelVals []string
}

type Exporter struct {
	registry *prometheus.Registry
	families map[string]*metricFamily
	series   *lru.Cache[seriesKey, *seriesEntry]
	mu       sync.Mutex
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
		registry: prometheus.NewRegistry(),
		families: make(map[string]*metricFamily),
	}
	e.series = lru.New[seriesKey, *seriesEntry](
		lru.WithCapacity(cfg.MaxCardinality),
		lru.WithOnEvict(func(key seriesKey, entry *seriesEntry) {
			key.family.vector.DeleteLabelValues(entry.labelVals...)
		}),
	)
	return e
}

func (e *Exporter) Name() string {
	return "prometheus"
}

// record updates the child retained by its vector until this series is evicted.
func (s *seriesEntry) record(kind api.MetricType, value float64) {
	switch kind {
	case api.TypeCounter:
		s.metric.(prometheus.Counter).Add(value)
	case api.TypeGauge:
		s.metric.(prometheus.Gauge).Set(value)
	case api.TypeGaugeAdd:
		s.metric.(prometheus.Gauge).Add(value)
	case api.TypeHistogram:
		s.metric.(prometheus.Observer).Observe(value)
	}
}

func familyKind(kind api.MetricType) api.MetricType {
	if kind == api.TypeGaugeAdd {
		return api.TypeGauge
	}
	return kind
}

// family runs under the exporter lock. Prometheus fixes the type and label
// names of a metric family when its vector is first registered.
func (e *Exporter) family(name string, kind api.MetricType, names []string, labels api.Labels) (*metricFamily, error) {
	kind = familyKind(kind)
	if f := e.families[name]; f != nil {
		if f.kind != kind || !slices.Equal(f.names, names) {
			return nil, errors.New("metric type or labels conflict with registered family")
		}
		return f, nil
	}
	// A histogram publishes three additional sample names. Registry.Register
	// accepts those collisions and Gather then fails the scrape.
	for _, suffix := range [...]string{"_bucket", "_sum", "_count"} {
		if base, ok := strings.CutSuffix(name, suffix); ok {
			if owner := e.families[base]; owner != nil && owner.kind == api.TypeHistogram {
				return nil, fmt.Errorf("metric %q conflicts with histogram %q", name, base)
			}
		}
		if kind == api.TypeHistogram && e.families[name+suffix] != nil {
			return nil, fmt.Errorf("histogram %q conflicts with metric %q", name, name+suffix)
		}
	}
	// A bad first observation must not register a family. The vector validates
	// subsequent label values when creating or looking up a child.
	for _, v := range labels {
		if !utf8.ValidString(v) {
			return nil, errors.New("invalid UTF-8 in metric label value")
		}
	}
	f := &metricFamily{kind: kind, names: slices.Clone(names)}
	switch kind {
	case api.TypeCounter:
		f.vector = prometheus.NewCounterVec(prometheus.CounterOpts{Name: name}, f.names).MetricVec
	case api.TypeGauge:
		f.vector = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, f.names).MetricVec
	case api.TypeHistogram:
		// Prometheus adds le to each bucket and panics on a duplicate when
		// the first child of the histogram vector is constructed.
		if _, exists := labels["le"]; exists {
			return nil, errors.New("le is a reserved histogram label")
		}
		f.vector = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Buckets: prometheus.DefBuckets}, f.names).MetricVec
	default:
		return nil, errors.New("unsupported metric type")
	}
	if err := e.registry.Register(f.vector); err != nil {
		return nil, err
	}
	e.families[name] = f
	return f, nil
}

func (e *Exporter) Record(name string, typ api.MetricType, value float64, labels api.Labels) error {
	if typ == api.TypeCounter && value < 0 {
		return errors.New("counter cannot decrease in value")
	}
	var names []string
	var sig seriesKey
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
	// Lookup refreshes eviction order. Resolve the family before touching the series.
	family, err := e.family(name, typ, names, labels)
	if err != nil {
		return err
	}
	sig.family = family
	if entry, ok := e.series.Get(sig); ok {
		entry.record(typ, value)
		return nil
	}
	vals := make([]string, len(names))
	for i, name := range names {
		vals[i] = labels[name]
	}
	metric, err := family.vector.GetMetricWithLabelValues(vals...)
	if err != nil {
		return err
	}
	entry := &seriesEntry{metric: metric, labelVals: vals}
	if err := e.series.Set(sig, entry); err != nil {
		family.vector.DeleteLabelValues(vals...)
		return err
	}
	entry.record(typ, value)
	return nil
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
