//go:build linux

package guest

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"strconv"
	"time"

	gp "opensbx/internal/guestprotocol"
)

// /proc files report zero size. Stop at the last required line rather than
// growing a buffer for all CPUs, interrupts or memory categories.
func procLines(proc fs.FS, path string, scan func([]byte) (bool, error)) error {
	f, err := proc.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 512), 4096)
	for s.Scan() {
		if done, err := scan(s.Bytes()); done || err != nil {
			return err
		}
	}
	if err := s.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func cpuTicks(proc fs.FS) (busy, steal uint64, err error) {
	err = procLines(proc, "stat", func(line []byte) (bool, error) {
		fields := bytes.Fields(line)
		if len(fields) < 9 || string(fields[0]) != "cpu" {
			return false, io.ErrUnexpectedEOF
		}
		for i, field := range fields[1:9] {
			n, err := strconv.ParseUint(string(field), 10, 64)
			if err != nil {
				return false, err
			}
			if i == 3 || i == 4 { // idle and iowait
				continue
			}
			if n > math.MaxUint64-busy {
				return false, errors.New("invalid guest CPU counters")
			}
			if i == 7 {
				steal = n
			} else {
				busy += n
			}
		}
		return true, nil
	})
	return busy, steal, err
}

// Only the VM's external interface counts. An absent interface or incomplete
// report leaves both counters unknown without losing the rest of the sample.
func networkBytes(proc fs.FS) (*uint64, *uint64) {
	var rx, tx uint64
	err := procLines(proc, "net/dev", func(line []byte) (bool, error) {
		name, values, _ := bytes.Cut(line, []byte(":"))
		if string(bytes.TrimSpace(name)) != "eth0" {
			return false, nil
		}
		fields := bytes.Fields(values)
		if len(fields) != 16 {
			return false, io.ErrUnexpectedEOF
		}
		var rxErr, txErr error
		rx, rxErr = strconv.ParseUint(string(fields[0]), 10, 64)
		tx, txErr = strconv.ParseUint(string(fields[8]), 10, 64)
		return true, errors.Join(rxErr, txErr)
	})
	if err != nil {
		return nil, nil
	}
	return &rx, &tx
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
	var mem [3]uint64
	keys := [...]string{"MemTotal:", "MemFree:", "MemAvailable:"}
	i := 0
	err = procLines(proc, "meminfo", func(line []byte) (bool, error) {
		fields := bytes.Fields(line)
		if len(fields) != 3 || string(fields[0]) != keys[i] || string(fields[2]) != "kB" {
			return false, errors.New("invalid guest memory counters")
		}
		n, err := strconv.ParseUint(string(fields[1]), 10, 64)
		if err != nil || n > math.MaxUint64/1024 {
			return false, errors.New("invalid guest memory counters")
		}
		mem[i] = n
		i++
		return i == len(mem), nil
	})
	if err != nil {
		return s, err
	}
	total, available := mem[0], mem[2]
	if total == 0 || available > total {
		return s, errors.New("invalid guest memory counters")
	}
	s.Limit, s.Usage = total*1024, (total-available)*1024
	err = procLines(proc, "loadavg", func(line []byte) (bool, error) {
		fields := bytes.Fields(line)
		if len(fields) < 4 {
			return false, errors.New("missing guest task counters")
		}
		running, total, _ := bytes.Cut(fields[3], []byte("/"))
		if _, err := strconv.ParseUint(string(running), 10, 64); err != nil {
			return false, err
		}
		n, err := strconv.ParseUint(string(total), 10, 64)
		s.PIDs = n
		return true, err
	})
	return s, err
}
