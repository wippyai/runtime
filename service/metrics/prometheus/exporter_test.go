// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"context"
	"math"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	api "github.com/wippyai/runtime/api/metrics"
)

func TestNewExporter(t *testing.T) {
	e := NewExporter()
	require.NotNil(t, e)
	assert.NotNil(t, e.registry)
	assert.NotNil(t, e.families)
}

func TestExporter_Name(t *testing.T) {
	e := NewExporter()
	assert.Equal(t, "prometheus", e.Name())
}

func TestExporter_RecordCounter(t *testing.T) {
	e := NewExporter()

	err := e.Record("test_counter", api.TypeCounter, 1.0, nil)
	require.NoError(t, err)

	err = e.Record("test_counter", api.TypeCounter, 2.0, nil)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_RecordCounterWithLabels(t *testing.T) {
	e := NewExporter()

	labels := api.Labels{"env": "test", "service": "api"}
	err := e.Record("requests_total", api.TypeCounter, 1.0, labels)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_RecordGauge(t *testing.T) {
	e := NewExporter()

	err := e.Record("test_gauge", api.TypeGauge, 42.0, nil)
	require.NoError(t, err)

	err = e.Record("test_gauge", api.TypeGauge, 100.0, nil)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_RecordGaugeWithLabels(t *testing.T) {
	e := NewExporter()

	labels := api.Labels{"host": "server1"}
	err := e.Record("memory_usage", api.TypeGauge, 1024.0, labels)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_RecordHistogram(t *testing.T) {
	e := NewExporter()

	err := e.Record("request_duration", api.TypeHistogram, 0.5, nil)
	require.NoError(t, err)

	err = e.Record("request_duration", api.TypeHistogram, 1.2, nil)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_RecordHistogramWithLabels(t *testing.T) {
	e := NewExporter()

	labels := api.Labels{"method": "GET", "path": "/api"}
	err := e.Record("http_duration", api.TypeHistogram, 0.05, labels)
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_Handler(t *testing.T) {
	e := NewExporter()

	_ = e.Record("test_counter", api.TypeCounter, 5.0, nil)
	_ = e.Record("test_gauge", api.TypeGauge, 10.0, nil)

	handler := e.Handler()
	require.NotNil(t, handler)

	req := httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, 200, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, "test_counter")
	assert.Contains(t, body, "test_gauge")
}

func TestExporter_Close(t *testing.T) {
	e := NewExporter()
	err := e.Close()
	assert.NoError(t, err)
}

func TestExporter_ConcurrentRecords(t *testing.T) {
	e := NewExporter()

	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func(id int) {
			for j := 0; j < 100; j++ {
				labels := api.Labels{"worker": string(rune('0' + id))}
				_ = e.Record("concurrent_counter", api.TypeCounter, 1.0, labels)
				_ = e.Record("concurrent_gauge", api.TypeGauge, float64(j), labels)
			}
			done <- true
		}(i)
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	// Verify metrics via handler output instead of accessing internal maps
	handler := e.Handler()
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	body := rec.Body.String()
	assert.Contains(t, body, "concurrent_counter")
	assert.Contains(t, body, "concurrent_gauge")
}

func TestAcquireSortedLabelKeys(t *testing.T) {
	t.Run("nil labels", func(t *testing.T) {
		result := acquireSortedLabelKeys(nil)
		assert.Nil(t, result)
	})

	t.Run("empty labels", func(t *testing.T) {
		result := acquireSortedLabelKeys(api.Labels{})
		assert.Nil(t, result)
	})

	t.Run("sorted keys", func(t *testing.T) {
		labels := api.Labels{"z": "1", "a": "2", "m": "3"}
		result := acquireSortedLabelKeys(labels)
		require.NotNil(t, result)
		assert.Equal(t, []string{"a", "m", "z"}, *result)
		releaseLabelSlice(result)
	})
}

func TestEncodedLabelBoundaries(t *testing.T) {
	require.Empty(t, encodeLabels(nil, nil))
	seen := make(map[string]bool)
	for _, labels := range []api.Labels{
		{"a": "", "b": "v"},
		{"a": "b", "v": ""},
		{"a": "one,two", "b": "three"},
		{"a": "one", "b": "two,three"},
		{"a": strings.Repeat("x", 128)},
		{strings.Repeat("x", 128): "a"},
	} {
		names := acquireSortedLabelKeys(labels)
		key := encodeLabels(*names, labels)
		releaseLabelSlice(names)
		require.False(t, seen[key], "label sets must have distinct keys")
		seen[key] = true
	}
}

func TestReleaseLabelSlice(t *testing.T) {
	t.Run("nil slice", func(t *testing.T) {
		releaseLabelSlice(nil)
	})

	t.Run("small slice returned to pool", func(t *testing.T) {
		s := make([]string, 0, 4)
		s = append(s, "a", "b")
		releaseLabelSlice(&s)
	})

	t.Run("large slice not returned", func(t *testing.T) {
		s := make([]string, 0, 16)
		releaseLabelSlice(&s)
	})
}

func TestExporter_SameLabelsDifferentValues(t *testing.T) {
	e := NewExporter()

	err := e.Record("metric", api.TypeCounter, 1.0, api.Labels{"env": "prod"})
	require.NoError(t, err)

	err = e.Record("metric", api.TypeCounter, 1.0, api.Labels{"env": "staging"})
	require.NoError(t, err)

	assert.Len(t, e.families, 1)
}

func TestExporter_HandlerOutputFormat(t *testing.T) {
	e := NewExporter()

	labels := api.Labels{"method": "GET"}
	_ = e.Record("http_requests_total", api.TypeCounter, 10.0, labels)

	handler := e.Handler()
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	body := rec.Body.String()
	assert.True(t, strings.Contains(body, "http_requests_total"))
	assert.True(t, strings.Contains(body, `method="GET"`))
}

func TestExporter_CardinalityCapEvictsOldSeries(t *testing.T) {
	e := NewExporterWithConfig(ExporterConfig{MaxCardinality: 5})

	for i := 0; i < 20; i++ {
		err := e.Record("card_test", api.TypeCounter, 1.0, api.Labels{"id": string(rune('a' + i))})
		require.NoError(t, err)
	}

	assert.Equal(t, 5, e.series.Len(), "live series must be capped at MaxCardinality")

	handler := e.Handler()
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	body := rec.Body.String()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "card_test{") {
			t.Logf("surviving series: %s", line)
		}
	}
}

func TestExporter_RegressionCardinalityDoesNotGrowUnbounded(t *testing.T) {
	const distinctLabels = 5000

	e := NewExporter()

	for i := 0; i < distinctLabels; i++ {
		_ = e.Record("regression_test", api.TypeCounter, 1.0, api.Labels{
			"request_id": strings.Repeat("x", i%10) + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)),
		})
	}

	assert.LessOrEqualf(t, e.series.Len(), defaultMaxCardinality,
		"series count must be bounded by defaultMaxCardinality=%d even with %d distinct labels",
		defaultMaxCardinality, distinctLabels)
}

func TestRecordRejectsInvalidObservationAndKeepsOriginalSeries(t *testing.T) {
	for _, tc := range []struct {
		labels api.Labels
		name   string
		typ    api.MetricType
		value  float64
	}{
		{api.Labels{"stage": "parse"}, "negative infinite counter", api.TypeCounter, math.Inf(-1)},
		{api.Labels{"stage": "parse"}, "negative counter", api.TypeCounter, -1},
		{api.Labels{"step": "parse"}, "changed labels", api.TypeCounter, 1},
		{api.Labels{"stage": "parse"}, "changed type", api.TypeGauge, 1},
		{api.Labels{"stage": "\xff"}, "invalid text", api.TypeCounter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewExporterWithConfig(ExporterConfig{MaxCardinality: 1})
			defer e.Close()
			labels := api.Labels{"stage": "parse"}
			require.NoError(t, e.Record("rows_total", api.TypeCounter, 2, labels))
			require.NotPanics(t, func() { require.Error(t, e.Record("rows_total", tc.typ, tc.value, tc.labels)) })
			require.NoError(t, e.Record("rows_total", api.TypeCounter, 3, labels))
			got, err := e.registry.Gather()
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Len(t, got[0].Metric, 1)
			require.Equal(t, 5.0, got[0].Metric[0].GetCounter().GetValue())
		})
	}
}

func TestSeriesIdentityPreservesLabelBoundaries(t *testing.T) {
	e := NewExporterWithConfig(ExporterConfig{MaxCardinality: 1})
	defer e.Close()
	for _, labels := range []api.Labels{{"a": "one,two", "b": "three"}, {"a": "one", "b": "two,three"}} {
		require.NoError(t, e.Record("items_total", api.TypeCounter, 1, labels))
	}
	got, err := e.registry.Gather()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Len(t, got[0].Metric, 1)
	require.Equal(t, "one", got[0].Metric[0].Label[0].GetValue())
}

func TestRecordAfterCloseKeepsLastObservation(t *testing.T) {
	e := NewExporter()
	require.NoError(t, e.Record("jobs_total", api.TypeCounter, 2, nil))
	require.NoError(t, e.Close())
	require.NoError(t, e.Close())
	require.Error(t, e.Record("jobs_total", api.TypeCounter, 5, nil))
	require.Error(t, e.Record("other_total", api.TypeCounter, 1, nil))
	families, err := e.registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Equal(t, 2.0, families[0].Metric[0].GetCounter().GetValue())
}

func TestCounterSpecialValues(t *testing.T) {
	for _, v := range []float64{math.Inf(1), math.NaN()} {
		e := NewExporter()
		require.NoError(t, e.Record("counter_total", api.TypeCounter, v, nil))
		families, err := e.registry.Gather()
		require.NoError(t, err)
		require.Len(t, families, 1)
		got := families[0].Metric[0].GetCounter().GetValue()
		if math.IsNaN(v) {
			require.True(t, math.IsNaN(got))
		} else {
			require.Equal(t, v, got)
		}
		require.NoError(t, e.Close())
	}
}

func TestRejectedRecordDoesNotRefreshSeries(t *testing.T) {
	e := NewExporterWithConfig(ExporterConfig{MaxCardinality: 2})
	t.Cleanup(func() { _ = e.Close() })
	record := func(label string, kind api.MetricType) error {
		return e.Record("jobs_total", kind, 1, api.Labels{"queue": label})
	}
	require.NoError(t, record("old", api.TypeCounter))
	require.NoError(t, record("recent", api.TypeCounter))
	require.Error(t, record("old", api.TypeGauge))
	require.NoError(t, record("new", api.TypeCounter))

	families, err := e.registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	var present []string
	for _, metric := range families[0].Metric {
		present = append(present, metric.GetLabel()[0].GetValue())
	}
	require.ElementsMatch(t, []string{"recent", "new"}, present)
}

func TestHistogramReservedLabelDoesNotRegisterFamily(t *testing.T) {
	e := NewExporter()
	t.Cleanup(func() { _ = e.Close() })
	require.Error(t, e.Record("latency_seconds", api.TypeHistogram, 1, api.Labels{"le": "1"}))
	require.NoError(t, e.Record("latency_seconds", api.TypeHistogram, 2, api.Labels{"route": "home"}))
	require.NoError(t, e.Record("queue_size", api.TypeGauge, 3, api.Labels{"le": "1"}))
	families, err := e.registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)
}

func TestHistogramSampleNameConflictKeepsScrapeValid(t *testing.T) {
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		for _, histogramFirst := range []bool{true, false} {
			firstName, secondName := "request_duration", "request_duration"+suffix
			firstKind, secondKind := api.TypeHistogram, api.TypeGauge
			if !histogramFirst {
				firstName, secondName = secondName, firstName
				firstKind, secondKind = secondKind, firstKind
			}
			t.Run(firstName+"_then_"+secondName, func(t *testing.T) {
				e := NewExporter()
				t.Cleanup(func() { _ = e.Close() })
				require.NoError(t, e.Record(firstName, firstKind, 1, nil))
				recordErr := e.Record(secondName, secondKind, 1, nil)
				families, scrapeErr := e.registry.Gather()
				require.NoError(t, scrapeErr)
				require.Error(t, recordErr)
				require.Len(t, families, 1)
				require.Equal(t, firstName, families[0].GetName())
			})
		}
	}
}

func TestIndependentMetricNamesWithHistogramSuffixes(t *testing.T) {
	e := NewExporter()
	t.Cleanup(func() { _ = e.Close() })
	require.NoError(t, e.Record("jobs", api.TypeGauge, 1, nil))
	require.NoError(t, e.Record("jobs_count", api.TypeCounter, 1, nil))
	require.NoError(t, e.Record("jobs_sum", api.TypeHistogram, 1, nil))
	require.NoError(t, e.Record("jobs_sum_extra", api.TypeGauge, 1, nil))
	families, err := e.registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 4)
}
