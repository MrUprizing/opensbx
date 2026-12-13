//go:build linux

package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

const rootfs = "/rootfs"
const pseudo = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC

func mount(src, target, typ string, flags uintptr, data string) error {
	if err := os.Mkdir(target, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// No workload has been admitted. Never follow an OCI symlink from a
	// mount target into the initramfs, even on a reused writable disk.
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		return fmt.Errorf("unsafe mount target %s", target)
	}
	if err := unix.Mount(src, target, typ, flags, data); err != nil {
		return fmt.Errorf("mount %s: %w", target, err)
	}
	return nil
}

func mountSystem(readOnly bool) error {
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
		if err := mount(m.src, m.target, m.src, m.flags, m.data); err != nil {
			return err
		}
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		// A virtio capacity change is asynchronous. Wait for the real drive
		// before attempting to mount a zero-capacity placeholder.
		size, err := os.ReadFile("/sys/class/block/vda/size")
		if _, statErr := os.Stat("/dev/vda"); statErr == nil && err == nil && string(size) != "0\n" {
			flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
			if readOnly {
				flags |= unix.MS_RDONLY
			}
			return mount("/dev/vda", rootfs, "ext4", flags, "")
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("missing guest root disk /dev/vda")
}

func mountDevices() error {
	if err := mount("tmpfs", rootfs+"/dev", "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "size=4m,mode=755"); err != nil {
		return err
	}
	for name, dev := range map[string][2]uint32{
		"null": {1, 3}, "zero": {1, 5}, "full": {1, 7}, "random": {1, 8}, "urandom": {1, 9}, "tty": {5, 0},
	} {
		target := rootfs + "/dev/" + name
		if err := unix.Mknod(target, unix.S_IFCHR|0666, int(unix.Mkdev(dev[0], dev[1]))); err != nil {
			return err
		}
		if err := os.Chmod(target, 0666); err != nil {
			return err
		}
	}
	if err := mount("/dev/pts", rootfs+"/dev/pts", "", unix.MS_BIND, ""); err != nil {
		return err
	}
	for link, to := range map[string]string{"ptmx": "pts/ptmx", "fd": "/proc/self/fd", "stdin": "fd/0", "stdout": "fd/1", "stderr": "fd/2"} {
		if err := os.Symlink(to, rootfs+"/dev/"+link); err != nil {
			return err
		}
	}
	return mount("tmpfs", rootfs+"/dev/shm", "tmpfs", pseudo, "size=64m,mode=1777")
}

func network(c gp.Config) error {
	ip := func(args ...string) error {
		return exec.Command("/bin/busybox", append([]string{"ip"}, args...)...).Run()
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
	if err := os.Mkdir(etc, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := os.Lstat(etc); err != nil || !info.IsDir() {
		return errors.New("unsafe /etc mount target")
	}
	// Avoid truncating an image hard link or following an absolute symlink.
	target := etc + "/resolv.conf"
	if info, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(target, nil, 0644); err != nil {
			return err
		}
	} else if err != nil || !info.Mode().IsRegular() {
		return errors.New("unsafe resolver mount target")
	}
	if err := os.WriteFile("/resolver", []byte("nameserver "+c.DNS+"\n"), 0644); err != nil {
		return err
	}
	if err := unix.Mount("/resolver", target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	return unix.Mount("", target, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|pseudo, "")
}

func taskLimit(limit int64) (*os.File, error) {
	if err := mount("cgroup2", "/cgroup", "cgroup2", pseudo, ""); err != nil {
		return nil, err
	}
	if err := os.WriteFile("/cgroup/cgroup.subtree_control", []byte("+pids"), 0600); err != nil {
		return nil, err
	}
	if err := os.Mkdir("/cgroup/workload", 0755); err != nil {
		return nil, err
	}
	if err := os.WriteFile("/cgroup/workload/pids.max", []byte(strconv.FormatInt(limit, 10)), 0600); err != nil {
		return nil, err
	}
	target := rootfs + "/sys/fs/cgroup"
	if err := unix.Mount("/cgroup/workload", target, "", unix.MS_BIND, ""); err != nil {
		return nil, err
	}
	if err := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|pseudo, ""); err != nil {
		return nil, err
	}
	return os.Open("/cgroup/workload")
}

func (a *agent) configure(c gp.Config) error {
	if err := validateConfig(c); err != nil {
		return err
	}
	if err := mountSystem(c.Security.ReadOnly); err != nil {
		return err
	}
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return err
	}
	defer root.Close()
	user, err := resolveUser(root, c.User)
	if err != nil {
		return err
	}
	if err := network(c); err != nil {
		return err
	}
	if err := mountDevices(); err != nil {
		return err
	}
	if err := mount("sysfs", rootfs+"/sys", "sysfs", pseudo|unix.MS_RDONLY, ""); err != nil {
		return err
	}
	if err := os.Mkdir(rootfs+"/proc", 0555); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if c.Security.ReadOnly {
		if err := mount("tmpfs", rootfs+"/tmp", "tmpfs", pseudo, "size=64m,mode=1777"); err != nil {
			return fmt.Errorf("%w: bounded tmp: %v", sandbox.ErrUnsupported, err)
		}
	}
	if c.Security.PIDs > 0 {
		a.cgroup, err = taskLimit(c.Security.PIDs)
		if err != nil {
			return fmt.Errorf("%w: pids cgroup: %v", sandbox.ErrUnsupported, err)
		}
	}
	a.config, a.user = c, user
	if err := a.startNamespace(); err != nil {
		return fmt.Errorf("%w: workload PID namespace: %v", sandbox.ErrUnsupported, err)
	}
	// Exercise the exact same cgroup, credential and seccomp path before
	// acknowledging configuration. Never downgrade unavailable controls.
	probe := helperCommand()
	id, err := a.start(probe, gp.Frame{Kind: "probe"})
	if err != nil {
		return fmt.Errorf("%w: guest launcher: %v", sandbox.ErrUnsupported, err)
	}
	defer id.close()
	if err := probe.Wait(); err != nil {
		return fmt.Errorf("%w: guest isolation probe: %v", sandbox.ErrUnsupported, err)
	}
	return nil
}
