//go:build linux

package guest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	gp "opensbx/internal/guestprotocol"
)

func cpuTicks(proc fs.FS) (uint64, error) {
	f, err := proc.Open("stat")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var user, nice, system, idle, ioWait, irq, softIRQ, steal uint64
	if _, err := fmt.Fscanf(f, "cpu %d %d %d %d %d %d %d %d", &user, &nice, &system, &idle, &ioWait, &irq, &softIRQ, &steal); err != nil {
		return 0, err
	}
	return user + nice + system + irq + softIRQ + steal, nil
}

func sampleStats() (gp.Stats, error) {
	return sampleProc(os.DirFS("/proc"))
}

func sampleProc(proc fs.FS) (gp.Stats, error) {
	var s gp.Stats
	before, err := cpuTicks(proc)
	if err != nil {
		return s, err
	}
	t := time.Now()
	time.Sleep(100 * time.Millisecond)
	after, err := cpuTicks(proc)
	if err != nil || after < before {
		return s, errors.New("invalid guest CPU counters")
	}
	// Linux exports /proc/stat in USER_HZ (100 ticks/s on amd64 and arm64).
	s.CPU = float64(after-before) / time.Since(t).Seconds()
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
