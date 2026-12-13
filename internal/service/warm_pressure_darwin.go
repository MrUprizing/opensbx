package service

import "golang.org/x/sys/unix"

func hostMemoryPressure() bool {
	// Darwin reports normal (1), warning (2) or critical (4).
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return err == nil && level >= 2
}
