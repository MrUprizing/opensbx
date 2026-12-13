//go:build !darwin && !linux

package service

func hostMemoryPressure() bool { return false }
