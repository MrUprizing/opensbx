//go:build linux

// Package probe contains the read-only checks shared by doctor and the daemon.
package probe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"opensbx/internal/runtimechoice"
)

const (
	Dir     = "/usr/local/lib/opensbx/firecracker"
	Helper  = Dir + "/host"
	Version = "1.18.0"
)

func Check(ctx context.Context) (string, error) {
	if err := runtimechoice.CheckFirecrackerHost(runtime.GOOS + "/" + runtime.GOARCH); err != nil {
		return "", err
	}
	if os.Geteuid() == 0 {
		return "", fmt.Errorf("run the Firecracker daemon as an unprivileged operator")
	}
	for _, path := range []string{"/dev/net/tun", "/sys/fs/cgroup/cgroup.controllers", Helper, Dir + "/kernel", Dir + "/initramfs", Dir + "/rootfs-initramfs", "/usr/bin/slirp4netns", "/usr/bin/unshare", "/usr/bin/nsenter", "/usr/sbin/nft"} {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("missing Firecracker prerequisite: %w", err)
		}
	}
	for _, name := range []string{"mke2fs", "setfacl"} {
		if _, err := exec.LookPath(name); err != nil {
			return "", err
		}
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("operator KVM access required for disk conversion: %w", err)
	}
	defer kvm.Close()
	if version, err := unix.IoctlRetInt(int(kvm.Fd()), 0xae00); err != nil || version != 12 {
		return "", fmt.Errorf("unexpected KVM API version %d: %v", version, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, name := range []string{"firecracker", "jailer"} {
		out, err := exec.CommandContext(ctx, Dir+"/"+name, "--version").Output()
		if err != nil {
			return "", fmt.Errorf("check %s: %w", name, err)
		}
		fields := strings.Fields(string(out))
		if len(fields) < 2 || strings.TrimPrefix(fields[1], "v") != Version {
			return "", fmt.Errorf("%s must be version %s", name, Version)
		}
	}
	return Version, nil
}
