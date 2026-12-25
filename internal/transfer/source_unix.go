//go:build unix

package transfer

import (
	"os"
	"syscall"
)

// A racing FIFO replacement must not block the open before f.Stat.
const tarReadFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY

func checkTarLinks(_ *os.File, expected, info os.FileInfo) error {
	if expected.Sys().(*syscall.Stat_t).Nlink != 1 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return invalid("hard links are not allowed")
	}
	return nil
}
