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
