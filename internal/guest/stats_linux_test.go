//go:build linux

package guest

import (
	"io/fs"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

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
