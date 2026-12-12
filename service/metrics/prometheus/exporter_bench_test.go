// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"strconv"
	"sync/atomic"
	"testing"

	api "github.com/wippyai/runtime/api/metrics"
)

func BenchmarkExporterRecord(b *testing.B) {
	for _, name := range []string{"unlabeled", "shared labels", "per-worker labels"} {
		b.Run(name, func(b *testing.B) {
			e := NewExporter()
			b.Cleanup(func() { _ = e.Close() })
			var workers atomic.Uint32
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var labels api.Labels
				switch name {
				case "shared labels":
					labels = api.Labels{"service": "app", "op": "record"}
				case "per-worker labels":
					id := workers.Add(1)
					labels = api.Labels{"service": strconv.FormatUint(uint64(id), 10), "op": "record"}
				}
				for pb.Next() {
					if err := e.Record("jobs_total", api.TypeCounter, 1, labels); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

func BenchmarkExporterSeriesEviction(b *testing.B) {
	e := NewExporterWithConfig(ExporterConfig{MaxCardinality: 32})
	b.Cleanup(func() { _ = e.Close() })
	var labels [64]api.Labels
	for i := range labels {
		labels[i] = api.Labels{"worker": strconv.Itoa(i)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := e.Record("jobs_total", api.TypeCounter, 1, labels[i%len(labels)]); err != nil {
			b.Fatal(err)
		}
	}
}
