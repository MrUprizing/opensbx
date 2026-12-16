package rootfs

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"opensbx/internal/firecracker/probe"
)

const assetDir = probe.Dir

// Keep command execution and filesystem operations local to one conversion
// or clone. Concurrent builds share only the per-reference locks.
type host struct {
	euid       func() int
	checkKit   func() error
	run        func(*exec.Cmd) error
	mkdirTemp  func(string, string) (string, error)
	createTemp func(string, string) (*os.File, error)
	openFile   func(string, int, os.FileMode) (*os.File, error)
	sync       func(*os.File) error
	link       func(string, string) error
	reflink    func(*os.File, *os.File) bool
}

func localHost() host {
	return host{
		euid: os.Geteuid, checkKit: probe.CheckKit, run: (*exec.Cmd).Run,
		mkdirTemp: os.MkdirTemp, createTemp: os.CreateTemp, openFile: os.OpenFile,
		sync: (*os.File).Sync, link: os.Link, reflink: reflink,
	}
}

// The converter has no interactive console. Keep a bounded diagnostic tail
// for operator logs without returning host paths to the API caller.
type converterLog []byte

func (l *converterLog) Write(p []byte) (int, error) {
	const limit = 4096
	n := len(p)
	if n >= limit {
		*l = append((*l)[:0], p[n-limit:]...)
	} else {
		if excess := len(*l) + n - limit; excess > 0 {
			*l = (*l)[excess:]
		}
		*l = append(*l, p...)
	}
	return n, nil
}

func (h host) launchConverter(ctx context.Context, config string) error {
	if h.euid() == 0 {
		return errors.New("run the converter as an unprivileged operator with KVM access")
	}
	if err := h.checkKit(); err != nil {
		return err
	}
	// The helper applies a per-process Landlock allowlist, then execs the VMM.
	// Conversion never uses sudo and never accepts a privileged invocation.
	cmd := exec.CommandContext(ctx, probe.Helper, "convert", config)
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	var diagnostic converterLog
	cmd.Stdout, cmd.Stderr = &diagnostic, &diagnostic
	err := h.run(cmd)
	if err != nil && ctx.Err() == nil {
		log.Printf("Firecracker converter failed: %v, output: %q", err, []byte(diagnostic))
	}
	return err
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
