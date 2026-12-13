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
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) == 3 && os.Args[1] == "convert" {
		return convert(os.Args[2])
	}
	if os.Geteuid() != 0 || len(os.Args) != 2 {
		return errors.New("expected privileged launcher operation")
	}
	owner, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if os.Getenv("SUDO_UID") == "" {
		owner, err = 0, nil
	}
	if err != nil || owner < 0 {
		return errors.New("invalid operator identity")
	}
	os.Clearenv()
	if err := os.Setenv("PATH", "/usr/sbin:/usr/bin:/sbin:/bin"); err != nil {
		return err
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	unix.Umask(0022)
	if err := probe.CheckJailBase(host.Base); err != nil {
		return err
	}
	if os.Args[1] != "remove" {
		if err := probe.CheckKit(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var result fcnet.Config
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return fmt.Errorf("cgroup v2 required: %w", err)
	}
	if os.Args[1] == "check" {
		if _, err := probe.LandlockABI(); err != nil {
			return err
		}
		f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if v, err := unix.IoctlRetInt(int(f.Fd()), 0xae00); err != nil || v != 12 {
			return fmt.Errorf("KVM API version %d: %v", v, err)
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	req, disk, err := host.Receive(0, os.Args[1] == "launch" || os.Args[1] == "prepare")
	if err != nil {
		return err
	}
	if disk != nil {
		defer disk.Close()
	}
	if !host.ValidID(req.ID) || !host.ValidID(req.Token) {
		return errors.New("invalid jail identity")
	}
	// Serialize even a canceled caller's in-flight helper against recovery.
	lock, err := os.Open(host.Base)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	switch os.Args[1] {
	case "launch", "prepare":
		if err := req.Validate(); err != nil {
			return err
		}
		result, err = launch(ctx, req, owner, os.Args[1] == "prepare", disk)
	case "remove":
		err = remove(ctx, req, owner)
	default:
		return errors.New("unsupported launcher operation")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func launch(ctx context.Context, r host.Request, owner int, preparing bool, disk *os.File) (fcnet.Config, error) {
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
	dir := host.Base + "/firecracker/" + r.ID
	root := host.Jail(r.ID)
	for _, path := range []string{dir, "/sys/fs/cgroup/opensbx/" + r.ID, "/run/opensbx-fcnet/" + r.ID} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return network, fmt.Errorf("cannot reserve Firecracker resource %s", path)
		}
	}
	// Publish the ownership proof before any mounts, processes or cgroups.
	stage, err := os.MkdirTemp(host.Base+"/firecracker", ".launch-")
	if err != nil {
		return network, err
	}
	defer os.RemoveAll(stage)
	if err := os.WriteFile(stage+"/owner", []byte(host.Marker(owner, r.ID, r.Token)), 0644); err != nil {
		return network, err
	}
	if err := os.Chmod(stage, 0711); err != nil {
		return network, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dir, unix.RENAME_NOREPLACE); err != nil {
		return network, err
	}
	uid := strconv.Itoa(r.UID())
	if err := os.Symlink(r.ID, host.Base+"/uids/"+uid); err != nil {
		return network, err
	}
	if err := os.Mkdir(root, 0711); err != nil {
		return network, err
	}
	if err := os.WriteFile(root+"/disk", nil, 0600); err != nil {
		return network, err
	}
	if err := unix.Mount(fmt.Sprintf("/proc/self/fd/%d", disk.Fd()), root+"/disk", "", unix.MS_BIND, ""); err != nil {
		return network, err
	}
	if r.ReadOnly {
		if err := unix.Mount("", root+"/disk", "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, ""); err != nil {
			return network, err
		}
	}
	// During creation the private disk may still be copying. Only expose a
	// separate zero-capacity drive until the daemon authenticates the clone.
	drive := "/disk"
	if preparing {
		drive = "/empty"
		if err := os.WriteFile(root+drive, nil, 0600); err != nil {
			return network, err
		}
		if err := os.Chown(root+drive, r.UID(), r.UID()); err != nil {
			return network, err
		}
	}
	for _, name := range []string{"kernel", "initramfs"} {
		if err := installAsset(probe.Dir+"/"+name, root+"/"+name); err != nil {
			return network, err
		}
	}
	args := []string{"--id", r.ID, "--exec-file", probe.Dir + "/firecracker", "--uid", uid, "--gid", uid,
		"--chroot-base-dir", host.Base, "--new-pid-ns", "--daemonize", "--cgroup-version", "2", "--parent-cgroup", "opensbx",
		"--cgroup", fmt.Sprintf("memory.max=%d", (r.Memory+128)<<20), "--cgroup", fmt.Sprintf("cpu.max=%d 100000", r.CPUs*100000)}
	if r.Network {
		var err error
		network, err = fcnet.Create(ctx, r.ID, r.UID(), r.Ports)
		if err != nil {
			return network, err
		}
		if network.Namespace != "" {
			args = append(args, "--netns", network.Namespace)
		}
	}
	cfg := map[string]any{
		"boot-source":    map[string]string{"kernel_image_path": "/kernel", "initrd_path": "/initramfs", "boot_args": "quiet reboot=k panic=1 pci=off"},
		"machine-config": probe.MachineConfig(r.CPUs, r.Memory),
		"drives":         []map[string]any{{"drive_id": "rootfs", "path_on_host": drive, "is_root_device": false, "is_read_only": r.ReadOnly, "cache_type": "Writeback"}},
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
	cmd := exec.CommandContext(ctx, probe.Dir+"/jailer", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return network, err
	}
	if err := os.Chmod(root, 0711); err != nil {
		return network, err
	}
	for _, name := range []string{"/api.sock", "/guest.sock"} {
		if err := publish(ctx, root+name, owner, r.UID()); err != nil {
			return network, err
		}
	}
	return network, nil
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

func remove(ctx context.Context, r host.Request, owner int) error {
	dir := host.Base + "/firecracker/" + r.ID
	cg := "/sys/fs/cgroup/opensbx/" + r.ID
	reservation := host.Base + "/uids/" + strconv.Itoa(r.UID())
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		// Never acknowledge deletion or touch orphaned resources when the
		// independent ownership proof has disappeared.
		return confirmAbsent(r.ID, reservation, cg, "/run/opensbx-fcnet/"+r.ID)
	}
	token, err := os.ReadFile(dir + "/owner")
	if err != nil || string(token) != host.Marker(owner, r.ID, r.Token) {
		return errors.New("refusing to remove unrelated jail")
	}
	if _, err := os.Stat(cg); err == nil {
		if err := os.WriteFile(cg+"/cgroup.kill", []byte("1"), 0200); err != nil {
			return err
		}
		if err := waitNotBusy(ctx, func() error { return os.Remove(cg) }); err != nil {
			return fmt.Errorf("remove VMM cgroup: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// A mount reference can outlive the last process in the cgroup. Keep
	// the UID reservation and ownership proof until the disk really unmounts.
	disk := host.Jail(r.ID) + "/disk"
	err = waitNotBusy(ctx, func() error { return unix.Unmount(disk, unix.UMOUNT_NOFOLLOW) })
	if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unmount VMM disk: %w", err)
	}
	if err := fcnet.Remove(ctx, r.ID); err != nil {
		return fmt.Errorf("remove VMM network: %w", err)
	}
	if target, err := os.Readlink(reservation); err == nil && target == r.ID {
		if err := os.Remove(reservation); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(host.Jail(r.ID)); err != nil {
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
