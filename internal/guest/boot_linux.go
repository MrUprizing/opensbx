//go:build linux

package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

const rootfs = "/rootfs"
const pseudo = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC

// The initramfs filesystem and kernel operations belong to one boot attempt.
type bootOps struct {
	mkdir          func(string, os.FileMode) error
	lstat          func(string) (os.FileInfo, error)
	mountFS        func(string, string, string, uintptr, string) error
	readFile       func(string) ([]byte, error)
	stat           func(string) (os.FileInfo, error)
	now            func() time.Time
	sleep          func(time.Duration)
	mknod          func(string, uint32, int) error
	chmod          func(string, os.FileMode) error
	symlink        func(string, string) error
	command        func(string, ...string) *exec.Cmd
	writeFile      func(string, []byte, os.FileMode) error
	open           func(string) (*os.File, error)
	openRoot       func(string) (*os.Root, error)
	startNamespace func(*agent) error
	start          func(*agent, *exec.Cmd, gp.Frame) (*identity, error)
}

func linuxBoot() bootOps {
	return bootOps{
		mkdir: os.Mkdir, lstat: os.Lstat, mountFS: unix.Mount,
		readFile: os.ReadFile, stat: os.Stat, now: time.Now, sleep: time.Sleep,
		mknod: unix.Mknod, chmod: os.Chmod, symlink: os.Symlink,
		command: exec.Command, writeFile: os.WriteFile, open: os.Open, openRoot: os.OpenRoot,
		startNamespace: linuxNamespace().startNamespace, start: (*agent).start,
	}
}

func (b bootOps) mount(src, target, typ string, flags uintptr, data string) error {
	if err := b.mkdir(target, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// No workload has been admitted. Never follow an OCI symlink from a
	// mount target into the initramfs, even on a reused writable disk.
	if info, err := b.lstat(target); err != nil || !info.IsDir() {
		return fmt.Errorf("unsafe mount target %s", target)
	}
	if err := b.mountFS(src, target, typ, flags, data); err != nil {
		return fmt.Errorf("mount %s: %w", target, err)
	}
	return nil
}

func (b bootOps) mountSystem(readOnly bool) error {
	for _, m := range []struct {
		src, target string
		flags       uintptr
		data        string
	}{
		{"proc", "/proc", pseudo, ""},
		{"sysfs", "/sys", pseudo, ""},
		{"devtmpfs", "/dev", unix.MS_NOSUID, ""},
		{"devpts", "/dev/pts", unix.MS_NOSUID | unix.MS_NOEXEC, "mode=620,ptmxmode=0666"},
	} {
		if err := b.mount(m.src, m.target, m.src, m.flags, m.data); err != nil {
			return err
		}
	}
	for deadline := b.now().Add(5 * time.Second); b.now().Before(deadline); {
		// A virtio capacity change is asynchronous. Wait for the real drive
		// before attempting to mount a zero-capacity placeholder.
		size, err := b.readFile("/sys/class/block/vda/size")
		if _, statErr := b.stat("/dev/vda"); statErr == nil && err == nil && string(size) != "0\n" {
			flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
			if readOnly {
				flags |= unix.MS_RDONLY
			}
			return b.mount("/dev/vda", rootfs, "ext4", flags, "")
		}
		b.sleep(time.Millisecond)
	}
	return errors.New("missing guest root disk /dev/vda")
}

// The trusted init is still the only userspace process resolving paths here.
// Validate every ancestor separately, including on restart after guest writes.
func (b bootOps) mountVolumes(mounts []sandbox.Mount) error {
	deadline := b.now().Add(5 * time.Second)
	for i, m := range mounts {
		target := rootfs
		for part := range strings.SplitSeq(m.Destination[1:], "/") {
			target += "/" + part
			if err := b.mkdir(target, 0755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if info, err := b.lstat(target); err != nil || !info.IsDir() {
				return fmt.Errorf("unsafe volume target %s", target)
			}
		}
		device := fmt.Sprintf("/dev/vd%c", 'b'+i)
		for {
			if _, err := b.stat(device); err == nil {
				break
			}
			if !b.now().Before(deadline) {
				return fmt.Errorf("missing guest volume %s", device)
			}
			b.sleep(time.Millisecond)
		}
		flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
		if m.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if err := b.mountFS(device, target, "ext4", flags, ""); err != nil {
			return fmt.Errorf("mount volume at %s: %w", m.Destination, err)
		}
	}
	return nil
}

func (b bootOps) mountDevices() error {
	if err := b.mount("tmpfs", rootfs+"/dev", "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "size=4m,mode=755"); err != nil {
		return err
	}
	for name, dev := range map[string][2]uint32{
		"null": {1, 3}, "zero": {1, 5}, "full": {1, 7}, "random": {1, 8}, "urandom": {1, 9}, "tty": {5, 0},
	} {
		target := rootfs + "/dev/" + name
		if err := b.mknod(target, unix.S_IFCHR|0666, int(unix.Mkdev(dev[0], dev[1]))); err != nil {
			return err
		}
		if err := b.chmod(target, 0666); err != nil {
			return err
		}
	}
	if err := b.mount("/dev/pts", rootfs+"/dev/pts", "", unix.MS_BIND, ""); err != nil {
		return err
	}
	for link, to := range map[string]string{"ptmx": "pts/ptmx", "fd": "/proc/self/fd", "stdin": "fd/0", "stdout": "fd/1", "stderr": "fd/2"} {
		if err := b.symlink(to, rootfs+"/dev/"+link); err != nil {
			return err
		}
	}
	return b.mount("tmpfs", rootfs+"/dev/shm", "tmpfs", pseudo, "size=64m,mode=1777")
}

func (b bootOps) network(c gp.Config) error {
	ip := func(args ...string) error {
		return b.command("/bin/busybox", append([]string{"ip"}, args...)...).Run()
	}
	if err := ip("link", "set", "lo", "up"); err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	if c.Address == "" {
		return nil
	}
	if err := ip("addr", "add", c.Address, "dev", "eth0"); err != nil {
		return err
	}
	if err := ip("link", "set", "eth0", "up"); err != nil {
		return err
	}
	if c.Gateway != "" {
		if err := ip("route", "add", "default", "via", c.Gateway, "dev", "eth0"); err != nil {
			return err
		}
	}
	if c.DNS == "" {
		return nil
	}
	etc := rootfs + "/etc"
	if err := b.mkdir(etc, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := b.lstat(etc); err != nil || !info.IsDir() {
		return errors.New("unsafe /etc mount target")
	}
	// Avoid truncating an image hard link or following an absolute symlink.
	target := etc + "/resolv.conf"
	if info, err := b.lstat(target); errors.Is(err, os.ErrNotExist) {
		if err := b.writeFile(target, nil, 0644); err != nil {
			return err
		}
	} else if err != nil || !info.Mode().IsRegular() {
		return errors.New("unsafe resolver mount target")
	}
	if err := b.writeFile("/resolver", []byte("nameserver "+c.DNS+"\n"), 0644); err != nil {
		return err
	}
	return b.bindReadOnly("/resolver", target)
}

func (b bootOps) bindReadOnly(source, target string) error {
	if err := b.mountFS(source, target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	return b.mountFS("", target, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|pseudo, "")
}

func (b bootOps) taskLimit(limit int64) (*os.File, error) {
	if err := b.mount("cgroup2", "/cgroup", "cgroup2", pseudo, ""); err != nil {
		return nil, err
	}
	if err := b.writeFile("/cgroup/cgroup.subtree_control", []byte("+pids"), 0600); err != nil {
		return nil, err
	}
	if err := b.mkdir("/cgroup/workload", 0755); err != nil {
		return nil, err
	}
	if err := b.writeFile("/cgroup/workload/pids.max", []byte(strconv.FormatInt(limit, 10)), 0600); err != nil {
		return nil, err
	}
	target := rootfs + "/sys/fs/cgroup"
	if err := b.bindReadOnly("/cgroup/workload", target); err != nil {
		return nil, err
	}
	return b.open("/cgroup/workload")
}

func (a *agent) configure(c gp.Config) error {
	return linuxBoot().configure(a, c)
}

func (b bootOps) configure(a *agent, c gp.Config) error {
	if err := validateConfig(c); err != nil {
		return err
	}
	if err := b.mountSystem(c.Security.ReadOnly); err != nil {
		return err
	}
	root, err := b.openRoot(rootfs)
	if err != nil {
		return err
	}
	defer root.Close()
	user, err := resolveUser(root, c.User)
	if err != nil {
		return err
	}
	if err := b.mountVolumes(c.Mounts); err != nil {
		return err
	}
	if err := b.network(c); err != nil {
		return err
	}
	if err := b.mountDevices(); err != nil {
		return err
	}
	if err := b.mount("sysfs", rootfs+"/sys", "sysfs", pseudo|unix.MS_RDONLY, ""); err != nil {
		return err
	}
	if err := b.mkdir(rootfs+"/proc", 0555); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if c.Security.ReadOnly {
		if err := b.mount("tmpfs", rootfs+"/tmp", "tmpfs", pseudo, "size=64m,mode=1777"); err != nil {
			return fmt.Errorf("%w: bounded tmp: %v", sandbox.ErrUnsupported, err)
		}
	}
	if c.Security.PIDs > 0 {
		a.cgroup, err = b.taskLimit(c.Security.PIDs)
		if err != nil {
			return fmt.Errorf("%w: pids cgroup: %v", sandbox.ErrUnsupported, err)
		}
	}
	a.config, a.user = c, user
	if err := b.startNamespace(a); err != nil {
		return fmt.Errorf("%w: workload PID namespace: %v", sandbox.ErrUnsupported, err)
	}
	// Exercise the exact same cgroup, credential and seccomp path before
	// acknowledging configuration. Never downgrade unavailable controls.
	probe := helperCommand()
	id, err := b.start(a, probe, gp.Frame{Kind: "probe"})
	if err != nil {
		return fmt.Errorf("%w: guest launcher: %v", sandbox.ErrUnsupported, err)
	}
	defer id.close()
	if err := probe.Wait(); err != nil {
		return fmt.Errorf("%w: guest isolation probe: %v", sandbox.ErrUnsupported, err)
	}
	return nil
}
