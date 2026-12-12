package testsupport

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// BenchmarkRenewal compares callers sharing one sandbox with independent
// sandboxes. Use a fixed iteration count to compare equal-size samples.
func BenchmarkRenewal(b *testing.B, setup func(*testing.B, []string) func(string) error) {
	b.Helper()
	for _, n := range []int{1, 2, 4, 8} {
		for _, shared := range []bool{false, true} {
			if shared && n == 1 {
				continue
			}
			b.Run(fmt.Sprintf("workers=%d/shared=%t", n, shared), func(b *testing.B) {
				ids := make([]string, n)
				for i := range ids {
					ids[i] = fmt.Sprintf("opensbx-%032x", i+1)
				}
				renew := setup(b, ids)
				samples := make([]time.Duration, b.N)
				start := make(chan struct{})
				var workers sync.WaitGroup
				for i, id := range ids {
					workers.Go(func() {
						<-start
						if shared {
							id = ids[0]
						}
						for j := i; j < b.N; j += n {
							at := time.Now()
							if err := renew(id); err != nil {
								b.Error(err)
								return
							}
							samples[j] = time.Since(at)
						}
					})
				}
				b.ReportAllocs()
				b.ResetTimer()
				close(start)
				workers.Wait()
				b.StopTimer()
				slices.Sort(samples)
				b.ReportMetric(float64(samples[(b.N-1)/2].Microseconds()), "p50-us")
				b.ReportMetric(float64(samples[(95*b.N-1)/100].Microseconds()), "p95-us")
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
			})
		}
	}
}
