package rootfs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"opensbx/internal/firecracker/probe"
)

const assetDir = probe.Dir

func launchConverter(ctx context.Context, config string) error {
	if os.Geteuid() == 0 {
		return errors.New("run the converter as an unprivileged operator with KVM access")
	}
	cmd := exec.CommandContext(ctx, assetDir+"/firecracker", "--no-api", "--config-file", config)
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd.Run()
}

func reflink(dst, src *os.File) bool {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil
}

func nextData(f *os.File, offset, size int64) (int64, error) {
	n, err := unix.Seek(int(f.Fd()), offset, unix.SEEK_DATA)
	switch {
	case errors.Is(err, unix.ENXIO):
		return size, nil
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
		return offset, nil
	}
	return n, err
}
