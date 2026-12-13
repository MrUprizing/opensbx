package testsupport

import (
	"flag"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRenewalBenchmarkDistributesTheSameWorkAcrossScenarios(t *testing.T) {
	// Use an uneven sample count to detect dropped remainders. Keep this test
	// serial: testing.Benchmark reads the process-wide iteration setting.
	previous := flag.Lookup("test.benchtime").Value.String()
	t.Cleanup(func() { require.NoError(t, flag.Set("test.benchtime", previous)) })
	require.NoError(t, flag.Set("test.benchtime", "17x"))

	var scenarios []map[string]int
	testing.Benchmark(func(b *testing.B) {
		BenchmarkRenewal(b, func(b *testing.B, ids []string) func(string) error {
			var mu sync.Mutex
			counts := make(map[string]int)
			if b.N == 17 {
				scenarios = append(scenarios, counts)
			}
			return func(id string) error {
				mu.Lock()
				defer mu.Unlock()
				counts[id]++
				return nil
			}
		})
	})
	var workloads [][]int
	for _, counts := range scenarios {
		var loads []int
		for _, n := range counts {
			loads = append(loads, n)
		}
		slices.Sort(loads)
		workloads = append(workloads, loads)
	}
	require.ElementsMatch(t, [][]int{
		{17}, {17}, {17}, {17}, // one worker or a shared sandbox
		{8, 9}, {4, 4, 4, 5}, {2, 2, 2, 2, 2, 2, 2, 3},
	}, workloads)
}
