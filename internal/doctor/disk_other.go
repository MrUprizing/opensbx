//go:build !unix && !windows

package doctor

import (
	"errors"
)

func freeDisk(string) (uint64, error) {
	return 0, errors.New("disk availability is unsupported on this platform")
}
