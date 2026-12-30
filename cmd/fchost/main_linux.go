// Command fchost runs a privileged jail operation or an unprivileged converter.
// Install a root-owned build; never install it setuid.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/fcnet"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/sandbox"
)

func main() {
	if err := nativeLauncher().run(os.Args, 0, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Keep process-wide changes and privileged operations local to one invocation.
// The installed helper always uses fixed paths, independent of the caller.
type launcher struct {
	jails
	uid, euid   int
	clearenv    func()
	setenv      func(string, string) error
	chdir       func(string) error
	umask       func(int) int
	checkBase   func(string) error
	checkKit    func() error
	landlockABI func() (uintptr, error)
	kvm         string
	ioctl       func(int, uint) (int, error)
	flock       func(int, int) error
	confine     func(map[string]uint64) error
	exec        func(string, []string, []string) error
}

type jails struct {
	base, kit, cgroups, networks string
	mount                        func(string, string, string, uintptr, string) error
	unmount                      func(string, int) error
	chown                        func(string, int, int) error
	createNetwork                func(context.Context, string, int, []string) (fcnet.Config, error)
	removeNetwork                func(context.Context, string) error
	publish                      func(context.Context, string, int, int) error
	removePath                   func(string) error
}

func nativeLauncher() launcher {
	return launcher{
		uid: os.Getuid(), euid: os.Geteuid(),
		clearenv: os.Clearenv, setenv: os.Setenv, chdir: os.Chdir, umask: unix.Umask,
		checkBase: probe.CheckJailBase, checkKit: probe.CheckKit, landlockABI: probe.LandlockABI,
		kvm: "/dev/kvm", ioctl: unix.IoctlRetInt, flock: unix.Flock,
		confine: confineConverter, exec: unix.Exec,
		jails: jails{
			base: host.Base, kit: probe.Dir, cgroups: "/sys/fs/cgroup", networks: "/run/opensbx-fcnet",
			mount: unix.Mount, unmount: unix.Unmount, chown: os.Chown,
			createNetwork: fcnet.Create, removeNetwork: fcnet.Remove, publish: publish, removePath: os.Remove,
		},
	}
}

func (l launcher) run(args []string, input int, output io.Writer) error {
	if len(args) == 3 && args[1] == "convert" {
		return l.convert(args[2])
	}
	if l.euid != 0 || len(args) != 2 {
		return errors.New("expected privileged launcher operation")
	}
	action := args[1]
	owner, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if os.Getenv("SUDO_UID") == "" {
		owner, err = 0, nil
	}
	if err != nil || owner < 0 {
		return errors.New("invalid operator identity")
	}
	l.clearenv()
	if err := l.setenv("PATH", "/usr/sbin:/usr/bin:/sbin:/bin"); err != nil {
		return err
	}
	if err := l.chdir("/"); err != nil {
		return err
	}
	l.umask(0022)
	if err := l.checkBase(l.base); err != nil {
		return err
	}
	if action != "remove" {
		if err := l.checkKit(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var result fcnet.Config
	if _, err := os.Stat(l.cgroups + "/cgroup.controllers"); err != nil {
		return fmt.Errorf("cgroup v2 required: %w", err)
	}
	if action == "check" {
		if _, err := l.landlockABI(); err != nil {
			return err
		}
		f, err := os.OpenFile(l.kvm, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if v, err := l.ioctl(int(f.Fd()), 0xae00); err != nil || v != 12 {
			return fmt.Errorf("KVM API version %d: %v", v, err)
		}
		return json.NewEncoder(output).Encode(result)
	}
	req, disk, err := host.Receive(input, action == "launch" || action == "prepare")
	if err != nil {
		return err
	}
	if disk != nil {
		defer disk.Close()
		for _, v := range req.Volumes {
			defer v.File.Close()
		}
	}
	if !host.ValidID(req.ID) || !host.ValidID(req.Token) {
		return errors.New("invalid jail identity")
	}
	// Serialize even a canceled caller's in-flight helper against recovery.
	lock, err := os.Open(l.base)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := l.flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	switch action {
	case "launch", "prepare":
		if err := req.Validate(); err != nil {
			return err
		}
		result, err = l.launch(ctx, req, owner, action == "prepare", disk)
	case "remove":
		err = l.remove(ctx, req, owner)
	default:
		return errors.New("unsupported launcher operation")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(result)
}

func (j jails) launch(ctx context.Context, r host.Request, owner int, preparing bool, disk *os.File) (fcnet.Config, error) {
	var network fcnet.Config
	var st unix.Stat_t
	if err := unix.Fstat(int(disk.Fd()), &st); err != nil {
		return network, err
	}
	mode := uint32(0600)
	if !preparing {
		mode = 0660 // ACL mask for the VMM
		if r.ReadOnly {
			mode = 0640
		}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != owner || st.Nlink != 1 || (!preparing && st.Size < 4096) || st.Mode&07777 != mode {
		return network, errors.New("expected private disk owned by operator")
	}
	seen := map[[2]uint64]bool{{st.Dev, st.Ino}: true}
	for _, v := range r.Volumes {
		if err := unix.Fstat(int(v.File.Fd()), &st); err != nil {
			return network, err
		}
		mode := uint32(0660)
		if v.ReadOnly {
			mode = 0640
		}
		key := [2]uint64{st.Dev, st.Ino}
		if seen[key] || st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != owner || st.Nlink != 1 ||
			st.Size != v.CapacityMiB<<20 || st.Mode&07777 != mode {
			return network, errors.New("expected distinct private volume owned by operator")
		}
		seen[key] = true
	}
	dir := j.base + "/firecracker/" + r.ID
	root := dir + "/root"
	for _, path := range []string{dir, j.cgroups + "/opensbx/" + r.ID, j.networks + "/" + r.ID} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return network, fmt.Errorf("cannot reserve Firecracker resource %s", path)
		}
	}
	// Publish the ownership proof before any mounts, processes or cgroups.
	stage, err := os.MkdirTemp(j.base+"/firecracker", ".launch-")
	if err != nil {
		return network, err
	}
	defer os.RemoveAll(stage)
	if err := j.reserveJail(stage, dir, r, owner); err != nil {
		return network, err
	}
	if err := j.bindDisk(root+"/disk", disk, r.ReadOnly); err != nil {
		return network, err
	}
	// During creation the private disk may still be copying. Only expose a
	// separate zero-capacity drive until the daemon authenticates the clone.
	drive := "/disk"
	if preparing {
		drive = "/empty"
		if err := os.WriteFile(root+drive, nil, 0600); err != nil {
			return network, err
		}
		if err := j.chown(root+drive, r.UID(), r.UID()); err != nil {
			return network, err
		}
	}
	for _, name := range []string{"kernel", "initramfs"} {
		if err := installAsset(j.kit+"/"+name, root+"/"+name); err != nil {
			return network, err
		}
	}
	uid := strconv.Itoa(r.UID())
	args := []string{"--id", r.ID, "--exec-file", j.kit + "/firecracker", "--uid", uid, "--gid", uid,
		"--chroot-base-dir", j.base, "--new-pid-ns", "--daemonize", "--cgroup-version", "2", "--parent-cgroup", "opensbx",
		"--cgroup", fmt.Sprintf("memory.max=%d", (r.Memory+128)<<20), "--cgroup", fmt.Sprintf("cpu.max=%d 100000", r.CPUs*100000)}
	if r.Network {
		var err error
		network, err = j.createNetwork(ctx, r.ID, r.UID(), r.Ports)
		if err != nil {
			return network, err
		}
		if network.Namespace != "" {
			args = append(args, "--netns", network.Namespace)
		}
	}
	drives := []map[string]any{{"drive_id": "rootfs", "path_on_host": drive, "is_root_device": false, "is_read_only": r.ReadOnly, "cache_type": "Writeback"}}
	for i, v := range r.Volumes {
		name := "volume" + strconv.Itoa(i)
		if err := j.bindDisk(root+"/"+name, v.File, v.ReadOnly); err != nil {
			return network, err
		}
		drives = append(drives, map[string]any{"drive_id": name, "path_on_host": "/" + name, "is_root_device": false, "is_read_only": v.ReadOnly, "cache_type": "Writeback"})
	}
	cfg := map[string]any{
		"boot-source":    map[string]string{"kernel_image_path": "/kernel", "initrd_path": "/initramfs", "boot_args": "quiet reboot=k panic=1 pci=off"},
		"machine-config": probe.MachineConfig(r.CPUs, r.Memory),
		"drives":         drives,
		"vsock":          map[string]any{"guest_cid": 3, "uds_path": "/guest.sock"},
	}
	if r.Network {
		cfg["network-interfaces"] = []map[string]string{{"iface_id": "eth0", "host_dev_name": network.TAP, "guest_mac": network.MAC}}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return network, err
	}
	if err := os.WriteFile(root+"/config.json", data, 0644); err != nil {
		return network, err
	}
	args = append(args, "--", "--api-sock", "/api.sock", "--config-file", "/config.json")
	cmd := exec.CommandContext(ctx, j.kit+"/jailer", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return network, err
	}
	if err := os.Chmod(root, 0711); err != nil {
		return network, err
	}
	for _, name := range []string{"/api.sock", "/guest.sock"} {
		if err := j.publish(ctx, root+name, owner, r.UID()); err != nil {
			return network, err
		}
	}
	return network, nil
}

func (j jails) reserveJail(stage, dir string, r host.Request, owner int) error {
	if err := os.WriteFile(stage+"/owner", []byte(host.Marker(owner, r.ID, r.Token)), 0644); err != nil {
		return err
	}
	if err := os.Chmod(stage, 0711); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dir, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	if err := os.Symlink(r.ID, j.base+"/uids/"+strconv.Itoa(r.UID())); err != nil {
		return err
	}
	return os.Mkdir(dir+"/root", 0711)
}

func (j jails) bindDisk(target string, disk *os.File, readOnly bool) error {
	if err := os.WriteFile(target, nil, 0600); err != nil {
		return err
	}
	if err := j.mount(fmt.Sprintf("/proc/self/fd/%d", disk.Fd()), target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	if readOnly {
		return j.mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, "")
	}
	return nil
}

func publish(ctx context.Context, path string, owner, uid int) error {
	// Socket publication is inside the launch lock. Avoid stalling other
	// sandboxes for a full polling interval on the usual fast path.
	delay := time.Millisecond
	for {
		var st unix.Stat_t
		err := unix.Lstat(path, &st)
		if err == nil {
			if st.Mode&unix.S_IFMT != unix.S_IFSOCK || int(st.Uid) != uid {
				return errors.New("unexpected VMM socket")
			}
			return os.Lchown(path, owner, -1)
		}
		if !errors.Is(err, unix.ENOENT) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", path, ctx.Err())
		case <-time.After(delay):
			delay = min(2*delay, 10*time.Millisecond)
		}
	}
}

func installAsset(src, dst string) error {
	if err := os.Link(src, dst); !errors.Is(err, unix.EXDEV) {
		return err
	}
	return copyAsset(src, dst)
}

func copyAsset(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func (j jails) remove(ctx context.Context, r host.Request, owner int) error {
	dir := j.base + "/firecracker/" + r.ID
	cg := j.cgroups + "/opensbx/" + r.ID
	reservation := j.base + "/uids/" + strconv.Itoa(r.UID())
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		// Never acknowledge deletion or touch orphaned resources when the
		// independent ownership proof has disappeared.
		return confirmAbsent(r.ID, reservation, cg, j.networks+"/"+r.ID)
	}
	token, err := os.ReadFile(dir + "/owner")
	if err != nil || string(token) != host.Marker(owner, r.ID, r.Token) {
		return errors.New("refusing to remove unrelated jail")
	}
	if _, err := os.Stat(cg); err == nil {
		if err := os.WriteFile(cg+"/cgroup.kill", []byte("1"), 0200); err != nil {
			return err
		}
		if err := waitNotBusy(ctx, func() error { return j.removePath(cg) }); err != nil {
			return fmt.Errorf("remove VMM cgroup: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// A mount reference can outlive the last process in the cgroup. Keep
	// the UID reservation and ownership proof until the disk really unmounts.
	// A partially launched jail may have no config. Probe every fixed slot.
	disks := []string{dir + "/root/disk"}
	for i := range sandbox.MaxMounts {
		disks = append(disks, dir+"/root/volume"+strconv.Itoa(i))
	}
	for _, disk := range disks {
		err = waitNotBusy(ctx, func() error { return j.unmount(disk, unix.UMOUNT_NOFOLLOW) })
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("unmount VMM disk: %w", err)
		}
	}
	if err := j.removeNetwork(ctx, r.ID); err != nil {
		return fmt.Errorf("remove VMM network: %w", err)
	}
	if target, err := os.Readlink(reservation); err == nil && target == r.ID {
		if err := j.removePath(reservation); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(dir + "/root"); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func waitNotBusy(ctx context.Context, release func() error) error {
	for {
		err := release()
		if !errors.Is(err, unix.EBUSY) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func confirmAbsent(id, reservation string, paths ...string) error {
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return fmt.Errorf("cannot confirm cleanup without jail ownership: %s", path)
		}
	}
	if target, err := os.Readlink(reservation); err == nil && target == id {
		return errors.New("orphaned Firecracker UID reservation")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
