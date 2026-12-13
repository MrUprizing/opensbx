package service

import (
	"os"
	"strconv"
	"strings"
)

func hostMemoryPressure() bool {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return false
	}
	return lowAvailableMemory(string(data))
}

func lowAvailableMemory(meminfo string) bool {
	// MemAvailable includes reclaimable cache, unlike MemFree.
	var total, available uint64
	var found bool
	for line := range strings.Lines(meminfo) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total, _ = strconv.ParseUint(fields[1], 10, 64)
		case "MemAvailable:":
			value, err := strconv.ParseUint(fields[1], 10, 64)
			available, found = value, err == nil
		}
	}
	return found && available < total/20
}
