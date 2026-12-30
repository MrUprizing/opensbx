//go:build linux

package guest

import (
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func BenchmarkGuestLifecycleSample(b *testing.B) {
	proc := os.DirFS("/proc")
	b.ReportAllocs()
	for b.Loop() {
		s, err := readProc(proc, 0, time.Time{})
		if err != nil || s.Limit == 0 || s.Counters.CPUNS == nil {
			b.Fatalf("sample: %+v, %v", s, err)
		}
	}
}

type procSamples struct {
	files fstest.MapFS
	next  string
}

func (p procSamples) Open(name string) (fs.File, error) {
	f, err := p.files.Open(name)
	if name == "stat" {
		p.files[name] = &fstest.MapFile{Data: []byte(p.next)}
	}
	return f, err
}

func TestSampleProcCounters(t *testing.T) {
	const stat = "cpu 10 20 30 40 50 60 70 80\n"
	const mem = "MemTotal: 100 kB\nMemFree: 10 kB\nMemAvailable: 25 kB\n"
	const load = "0.50 0.40 0.30 1/35 1\n"
	for _, tc := range []struct {
		name, before, after, memory, tasks, failure string
	}{
		{"missing stat", "", "", "", "", "stat"},
		{"bad stat", "cpu 1", "", "", "", "EOF"},
		{"oversized stat", "cpu " + strings.Repeat("1", 4096), "", "", "", "too long"},
		{"truncated meminfo", stat, stat, "MemTotal: 50 kB\n", "", "EOF"},
		{"invalid tick", "cpu 1 x 0 0 0 0 0 0", "", "", "", "invalid syntax"},
		{"sum overflow", "cpu 18446744073709551615 1 0 0 0 0 0 0", "", "", "", "invalid guest CPU"},
		{"memory overflow", stat, stat, "MemTotal: 18014398509481984 kB", "", "invalid guest memory"},
		{"memory unit", stat, stat, "MemTotal: 2 MB", "", "invalid guest memory"},
		{"bad load", stat, stat, mem, "0 0 0 x/35", "invalid syntax"},
		{"missing total", stat, stat, mem, "0 0 0 1/", "invalid syntax"},
		{"counter reset", stat, "cpu 0 0 0 0 0 0 0 0", "", "", "invalid guest CPU"},
		{"missing memory", stat, stat, "", "", "meminfo"},
		{"impossible memory", stat, stat, "MemTotal: 2 kB\nMemFree: 1 kB\nMemAvailable: 3 kB", "", "invalid guest memory"},
		{"missing load", stat, stat, mem, "", "loadavg"},
		{"short load", stat, stat, mem, "0 0 0", "missing guest task"},
		{"valid", stat, "cpu 11 21 31 1000 2000 61 71 81", mem, load, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				proc := fstest.MapFS{}
				for name, text := range map[string]string{"stat": tc.before, "meminfo": tc.memory, "loadavg": tc.tasks} {
					if text != "" {
						proc[name] = &fstest.MapFile{Data: []byte(text)}
					}
				}
				stats, err := sampleProc(procSamples{proc, tc.after})
				if tc.failure != "" {
					require.ErrorContains(t, err, tc.failure)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 60.0, stats.CPU)
				require.EqualValues(t, 1950000000, *stats.Counters.CPUNS)
				require.Nil(t, stats.Counters.RXBytes)
				require.EqualValues(t, 100*1024, stats.Limit)
				require.EqualValues(t, 75*1024, stats.Usage)
				require.EqualValues(t, 35, stats.PIDs)
			})
		})
	}
}

func TestGuestInterfaceCounters(t *testing.T) {
	proc := fstest.MapFS{"net/dev": {Data: []byte("lo: 7 0 0 0 0 0 0 0 7 0 0 0 0 0 0 0\n eth0: 91 0 0 0 0 0 0 0 25 0 0 0 0 0 0 0\n")}}
	rx, tx := networkBytes(proc)
	require.EqualValues(t, 91, *rx)
	require.EqualValues(t, 25, *tx)
	for _, body := range []string{"eth0: 10", "eth0: x 0 0 0 0 0 0 0 25 0 0 0 0 0 0 0"} {
		proc["net/dev"].Data = []byte(body)
		rx, tx = networkBytes(proc)
		require.Nil(t, rx)
		require.Nil(t, tx)
	}
}
