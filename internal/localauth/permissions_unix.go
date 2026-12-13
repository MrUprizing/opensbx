//go:build unix

package localauth

import (
	"fmt"
	"os"
	"syscall"
)

func createPrivate(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".api.key-*")
}

func checkPrivate(path string, directory bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return fmt.Errorf("%s must belong to the current user", path)
	}
	if directory {
		if info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("%s must not be writable by other users; use chmod 700", path)
		}
	} else if info.Mode().Perm() != 0600 {
		return fmt.Errorf("%s must be private; use chmod 600", path)
	}
	return nil
}
