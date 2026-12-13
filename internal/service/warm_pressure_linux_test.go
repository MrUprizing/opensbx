package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPressureUsesReclaimableLinuxMemory(t *testing.T) {
	const base = "MemTotal: 100000 kB\nMemFree: 40 kB\n"
	require.False(t, lowAvailableMemory(base))
	require.False(t, lowAvailableMemory(base+"MemAvailable: 70000 kB\n"))
	require.False(t, lowAvailableMemory(base+"MemAvailable: unknown kB\n"))
	require.True(t, lowAvailableMemory(base+"MemAvailable: 4000 kB\n"))
}
