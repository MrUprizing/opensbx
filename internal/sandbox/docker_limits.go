package sandbox

import (
	"fmt"
	"math"
)

// DockerLimits holds the effective values sent to and inspected from Docker.
type DockerLimits struct {
	MemoryBytes int64
	NanoCPUs    int64
}

func (r ResourceLimits) DockerLimits() (DockerLimits, error) {
	r = r.WithDefaults()
	// Docker uses a 100 ms CPU period with a minimum quota of 1 ms.
	// Check before converting: zero NanoCPUs would disable the quota.
	if math.IsNaN(r.CPUs) || r.CPUs < 0.01 || r.CPUs > 4 {
		return DockerLimits{}, fmt.Errorf("%w: Docker requires between 0.01 and 4 CPUs", ErrInvalidInput)
	}
	if r.MemoryMB < 6 || r.MemoryMB > 8192 {
		return DockerLimits{}, fmt.Errorf("%w: Docker requires between 6 and 8192 MiB of memory", ErrInvalidInput)
	}
	return DockerLimits{MemoryBytes: r.MemoryMB << 20, NanoCPUs: int64(r.CPUs * 1e9)}, nil
}
