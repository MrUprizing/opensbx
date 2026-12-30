//go:build linux

package guest

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	gp "opensbx/internal/guestprotocol"
)

func cpuTicks(proc fs.FS) (busy, steal uint64, err error) {
	f, err := proc.Open("stat")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var user, nice, system, idle, ioWait, irq, softIRQ uint64
	// Read the aggregate line in one syscall instead of scanning /proc/stat
	// one byte at a time (including on a warm handoff).
	if _, err := fmt.Fscanf(bufio.NewReaderSize(f, 256), "cpu %d %d %d %d %d %d %d %d", &user, &nice, &system, &idle, &ioWait, &irq, &softIRQ, &steal); err != nil {
		return 0, 0, err
	}
	return user + nice + system + irq + softIRQ, steal, nil
}

// Only the VM's external interface counts. An absent interface or incomplete
// report leaves both counters unknown without losing the rest of the sample.
func networkBytes(proc fs.FS) (*uint64, *uint64) {
	b, err := fs.ReadFile(proc, "net/dev")
	if err != nil {
		return nil, nil
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		name, values, _ := strings.Cut(line, ":")
		if strings.TrimSpace(name) != "eth0" {
			continue
		}
		fields := strings.Fields(values)
		if len(fields) != 16 {
			break
		}
		rx, rxErr := strconv.ParseUint(fields[0], 10, 64)
		tx, txErr := strconv.ParseUint(fields[8], 10, 64)
		if rxErr == nil && txErr == nil {
			return &rx, &tx
		}
	}
	return nil, nil
}

func sampleStats() (gp.Stats, error) {
	return sampleProc(os.DirFS("/proc"))
}

func sampleProc(proc fs.FS) (gp.Stats, error) {
	before, steal, err := cpuTicks(proc)
	if err != nil {
		return gp.Stats{}, err
	}
	t := time.Now()
	time.Sleep(100 * time.Millisecond)
	return readProc(proc, before+steal, t)
}

func readProc(proc fs.FS, before uint64, t time.Time) (gp.Stats, error) {
	var s gp.Stats
	busy, steal, err := cpuTicks(proc)
	if err != nil || busy+steal < before || busy > math.MaxUint64/10_000_000 {
		return s, errors.New("invalid guest CPU counters")
	}
	// Linux exports /proc/stat in USER_HZ (100 ticks/s on amd64 and arm64).
	if !t.IsZero() {
		s.CPU = float64(busy+steal-before) / time.Since(t).Seconds()
	}
	s.Counters.CPUNS = new(busy * 10_000_000)
	s.Counters.RXBytes, s.Counters.TXBytes = networkBytes(proc)
	b, err := fs.ReadFile(proc, "meminfo")
	if err != nil {
		return s, err
	}
	var total, available uint64
	if _, err := fmt.Sscanf(string(b), "MemTotal: %d kB\nMemFree: %d kB\nMemAvailable: %d kB", &total, new(uint64), &available); err != nil || total == 0 || available > total {
		return s, errors.New("invalid guest memory counters")
	}
	s.Limit, s.Usage = total*1024, (total-available)*1024
	b, err = fs.ReadFile(proc, "loadavg")
	if err != nil {
		return s, err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 4 {
		return s, errors.New("missing guest task counters")
	}
	_, err = fmt.Sscanf(fields[3], "%d/%d", new(uint64), &s.PIDs)
	return s, err
}
