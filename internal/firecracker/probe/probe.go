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

type installation func(string, *unix.Stat_t) error

// Validate each path component: a root-owned file is not a trust anchor if
// another user can replace it through a writable directory or a symlink.
func (lstat installation) trusted(path string, kind uint32, executable bool) error {
	var st unix.Stat_t
	if err := lstat(path, &st); err != nil {
		return fmt.Errorf("check Firecracker installation %s: %w", path, err)
	}
	if st.Uid != 0 || st.Mode&unix.S_IFMT != kind || st.Mode&06022 != 0 ||
		(executable && st.Mode&0111 != 0111) {
		return fmt.Errorf("unsafe Firecracker installation: %s must be root-owned with safe permissions and type", path)
	}
	return nil
}

// CheckHelper is also used for cleanup, which must remain possible when a
// kernel, initramfs or VMM binary has gone missing.
func CheckHelper() error {
	return installation(unix.Lstat).checkHelper()
}

func (i installation) checkHelper() error {
	for _, dir := range []string{"/", "/usr", "/usr/local", "/usr/local/lib", "/usr/local/lib/opensbx", Dir} {
		if err := i.trusted(dir, unix.S_IFDIR, false); err != nil {
			return err
		}
	}
	return i.trusted(Helper, unix.S_IFREG, true)
}

func CheckKit() error {
	return installation(unix.Lstat).checkKit()
}

func (i installation) checkKit() error {
	if err := i.checkHelper(); err != nil {
		return err
	}
	for _, name := range []string{"firecracker", "jailer", "kernel", "initramfs", "rootfs-initramfs"} {
		if err := i.trusted(Dir+"/"+name, unix.S_IFREG, name == "firecracker" || name == "jailer"); err != nil {
			return err
		}
	}
	return nil
}

func CheckJailBase(base string) error {
	return installation(unix.Lstat).checkJailBase(base)
}

func (i installation) checkJailBase(base string) error {
	for _, dir := range []string{"/srv", base, base + "/firecracker", base + "/uids"} {
		if err := i.trusted(dir, unix.S_IFDIR, false); err != nil {
			return err
		}
	}
	return nil
}

// ABI 3 added TRUNCATE, needed to protect files outside the conversion set.
func LandlockABI() (uintptr, error) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	return checkABI(abi, errno)
}

func checkABI(abi uintptr, errno unix.Errno) (uintptr, error) {
	if errno != 0 {
		return 0, fmt.Errorf("host must support Landlock ABI 3 or newer for Firecracker conversion: %w", errno)
	}
	if abi < 3 {
		return 0, fmt.Errorf("host must support Landlock ABI 3 or newer for Firecracker conversion, got %d", abi)
	}
	return abi, nil
}

// MachineConfig requests transparent huge pages for both jailed and conversion
// VMs. Firecracker requires 2 MiB alignment for this hint; never round up RAM
// or require a preallocated hugetlb pool.
func MachineConfig(cpus int, memoryMiB int64) map[string]any {
	return machineConfig(cpus, memoryMiB, "/sys/kernel/mm/transparent_hugepage/enabled")
}

func machineConfig(cpus int, memoryMiB int64, hugePageMode string) map[string]any {
	cfg := map[string]any{"vcpu_count": cpus, "mem_size_mib": memoryMiB}
	if memoryMiB%2 == 0 {
		mode, err := os.ReadFile(hugePageMode)
		if err == nil && (strings.Contains(string(mode), "[madvise]") || strings.Contains(string(mode), "[always]")) {
			cfg["huge_pages"] = "Transparent"
		}
	}
	return cfg
}

type host struct {
	platform string
	uid      int
	kit      installation
	landlock func() (uintptr, error)
	stat     func(string) (os.FileInfo, error)
	lookPath func(string) (string, error)
	openFile func(string, int, os.FileMode) (*os.File, error)
	ioctl    func(int, uint) (int, error)
	output   func(*exec.Cmd) ([]byte, error)
}

func Check(ctx context.Context) (string, error) {
	h := host{
		platform: runtime.GOOS + "/" + runtime.GOARCH, uid: os.Geteuid(),
		kit: unix.Lstat, landlock: LandlockABI, stat: os.Stat, lookPath: exec.LookPath,
		openFile: os.OpenFile, ioctl: unix.IoctlRetInt, output: (*exec.Cmd).Output,
	}
	return h.check(ctx)
}

func (h host) check(ctx context.Context) (string, error) {
	if err := runtimechoice.CheckFirecrackerHost(h.platform); err != nil {
		return "", err
	}
	if h.uid == 0 {
		return "", fmt.Errorf("run the Firecracker daemon as an unprivileged operator")
	}
	if err := h.kit.checkKit(); err != nil {
		return "", err
	}
	if _, err := h.landlock(); err != nil {
		return "", err
	}
	for _, path := range []string{"/dev/net/tun", "/sys/fs/cgroup/cgroup.controllers", "/usr/bin/slirp4netns", "/usr/bin/unshare", "/usr/bin/nsenter", "/usr/sbin/nft"} {
		if _, err := h.stat(path); err != nil {
			return "", fmt.Errorf("missing Firecracker prerequisite: %w", err)
		}
	}
	for _, name := range []string{"mke2fs", "setfacl"} {
		if _, err := h.lookPath(name); err != nil {
			return "", err
		}
	}
	kvm, err := h.openFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("operator KVM access required for disk conversion: %w", err)
	}
	defer kvm.Close()
	if version, err := h.ioctl(int(kvm.Fd()), 0xae00); err != nil || version != 12 {
		return "", fmt.Errorf("unexpected KVM API version %d: %v", version, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, name := range []string{"firecracker", "jailer"} {
		out, err := h.output(exec.CommandContext(ctx, Dir+"/"+name, "--version"))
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
