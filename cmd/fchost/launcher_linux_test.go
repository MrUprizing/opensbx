package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/fcnet"
	"opensbx/internal/firecracker/host"
)

type jailFixture struct {
	launcher
	req                        host.Request
	disk                       *os.File
	dir, root, reservation, cg string
}

func newJail(t *testing.T) *jailFixture {
	t.Helper()
	t.Setenv("SUDO_UID", strconv.Itoa(os.Geteuid()))
	base := t.TempDir()
	req := host.Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32), CPUs: 2, Memory: 257}
	dir := base + "/firecracker/" + req.ID
	for _, sub := range []string{"firecracker", "uids", "kit", "cg/opensbx", "net"} {
		require.NoError(t, os.MkdirAll(base+"/"+sub, 0700))
	}
	for _, file := range []string{"cg/cgroup.controllers", "kvm", "kit/kernel", "kit/initramfs"} {
		require.NoError(t, os.WriteFile(base+"/"+file, []byte(file), 0600))
	}
	require.NoError(t, os.WriteFile(base+"/kit/jailer", []byte(`#!/bin/sh
printf '%s\n' "$@" > "${0%/*}/args"
`), 0700))
	disk, err := os.CreateTemp(base, "disk")
	require.NoError(t, err)
	t.Cleanup(func() { disk.Close() })
	require.NoError(t, disk.Truncate(4096))
	require.NoError(t, disk.Chmod(0660))
	// Build from zero so an unexpected privileged call can never reach the host.
	return &jailFixture{
		req: req, disk: disk, dir: dir, root: dir + "/root",
		reservation: base + "/uids/" + strconv.Itoa(req.UID()), cg: base + "/cg/opensbx/" + req.ID,
		launcher: launcher{
			clearenv: func() {}, setenv: func(string, string) error { return nil },
			chdir: func(string) error { return nil }, umask: func(int) int { return 0 },
			checkBase: func(string) error { return nil }, checkKit: func() error { return nil },
			landlockABI: func() (uintptr, error) { return 3, nil },
			kvm:         base + "/kvm", flock: unix.Flock,
			jails: jails{
				base: base, kit: base + "/kit", cgroups: base + "/cg", networks: base + "/net",
				mount:      func(string, string, string, uintptr, string) error { return nil },
				unmount:    func(string, int) error { return unix.EINVAL },
				removePath: os.Remove, removeNetwork: func(context.Context, string) error { return nil },
			},
		},
	}
}

func (f *jailFixture) invoke(t *testing.T, action string) (fcnet.Config, error) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	packet, err := json.Marshal(f.req)
	require.NoError(t, err)
	var rights []byte
	if action == "launch" || action == "prepare" {
		fds := []int{int(f.disk.Fd())}
		for _, v := range f.req.Volumes {
			fds = append(fds, int(v.File.Fd()))
		}
		rights = unix.UnixRights(fds...)
	}
	require.NoError(t, unix.Sendmsg(pair[0], packet, rights, nil, 0))
	var out bytes.Buffer
	var cfg fcnet.Config
	err = f.run([]string{"host", action}, pair[1], &out)
	if err != nil {
		require.Empty(t, out.String())
		return cfg, err
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &cfg))
	return cfg, nil
}

func TestJailAbortsWhenAdditionalDiskCannotBeBound(t *testing.T) {
	f := newJail(t)
	disk, err := os.CreateTemp(f.base, "volume")
	require.NoError(t, err)
	require.NoError(t, disk.Truncate(1<<20))
	require.NoError(t, disk.Chmod(0660))
	f.req.Volumes = []host.Volume{{File: disk, CapacityMiB: 1}}
	f.mount = func(_, target, _ string, _ uintptr, _ string) error {
		if target == f.root+"/volume0" {
			return unix.EPERM
		}
		return nil
	}
	_, err = f.invoke(t, "launch")
	require.ErrorIs(t, err, unix.EPERM)
	require.NoFileExists(t, f.root+"/config.json")
	require.NoError(t, disk.Close())
	_, err = f.launch(t.Context(), f.req, os.Geteuid(), false, f.disk)
	require.ErrorIs(t, err, unix.EBADF)
}

func TestJailPinsDistinctDisksAndRetainsUIDUntilAllUnmount(t *testing.T) {
	f := newJail(t)
	for _, ro := range []bool{false, true} {
		volume, err := os.CreateTemp(f.base, "volume")
		require.NoError(t, err)
		defer volume.Close()
		require.NoError(t, volume.Truncate(1<<20))
		mode := os.FileMode(0660)
		if ro {
			mode = 0640
		}
		require.NoError(t, volume.Chmod(mode))
		f.req.Volumes = append(f.req.Volumes, host.Volume{CapacityMiB: 1, ReadOnly: ro, File: volume})
	}
	f.req.Volumes[0].CapacityMiB = 2
	_, err := f.invoke(t, "launch")
	require.ErrorContains(t, err, "private volume")
	require.NoDirExists(t, f.dir)
	f.req.Volumes[0].CapacityMiB = 1
	version := f.req.Volumes[1]
	f.req.Volumes[1] = f.req.Volumes[0]
	_, err = f.invoke(t, "launch")
	require.ErrorContains(t, err, "distinct")
	require.NoDirExists(t, f.dir)
	f.req.Volumes[1] = version
	f.publish = func(context.Context, string, int, int) error { return nil }
	var binds []string
	var remounts []string
	f.mount = func(source, target, _ string, flags uintptr, _ string) error {
		if flags&unix.MS_REMOUNT != 0 {
			require.NotZero(t, flags&unix.MS_RDONLY)
			remounts = append(remounts, target)
		} else {
			expected := []*os.File{f.disk, f.req.Volumes[0].File, version.File}[len(binds)]
			require.True(t, os.SameFile(statFile(t, expected.Name()), statFile(t, source)))
			binds = append(binds, target)
		}
		return nil
	}
	_, err = f.invoke(t, "launch")
	require.NoError(t, err)
	require.Equal(t, []string{f.root + "/disk", f.root + "/volume0", f.root + "/volume1"}, binds)
	require.Equal(t, []string{f.root + "/volume1"}, remounts)
	var cfg struct {
		Drives []map[string]any `json:"drives"`
	}
	require.NoError(t, json.Unmarshal([]byte(mustReadFile(t, f.root+"/config.json")), &cfg))
	require.Len(t, cfg.Drives, 3)
	for i, vol := range f.req.Volumes {
		require.Equal(t, fmt.Sprintf("/volume%d", i), cfg.Drives[i+1]["path_on_host"])
		require.Equal(t, vol.ReadOnly, cfg.Drives[i+1]["is_read_only"])
	}
	f.req.Volumes = nil // recovery has no launch request
	f.unmount = func(path string, flags int) error {
		require.Equal(t, unix.UMOUNT_NOFOLLOW, flags)
		if path == f.root+"/volume1" {
			return unix.EPERM
		}
		return unix.EINVAL
	}
	_, err = f.invoke(t, "remove")
	require.ErrorIs(t, err, unix.EPERM)
	require.FileExists(t, f.dir+"/owner")
	uid, err := os.Readlink(f.reservation)
	require.NoError(t, err)
	require.Equal(t, f.req.ID, uid)
	f.unmount = func(string, int) error { return unix.ENOENT }
	_, err = f.invoke(t, "remove")
	require.NoError(t, err)
	require.NoDirExists(t, f.dir)
}

func TestLauncherPreflight(t *testing.T) {
	l := nativeLauncher()
	require.Equal(t, host.Base, l.base)
	require.Equal(t, host.Jail(strings.Repeat("c", 32)), l.base+"/firecracker/"+strings.Repeat("c", 32)+"/root")
	require.ErrorContains(t, l.run([]string{"host"}, -1, io.Discard), "expected privileged")
	f := newJail(t)
	check := func() error { return f.run([]string{"host", "check"}, -1, io.Discard) }
	f.euid = 1000
	require.ErrorContains(t, check(), "expected privileged")
	f.euid = 0
	for _, bad := range []string{"-1", "x"} {
		t.Setenv("SUDO_UID", bad)
		require.ErrorContains(t, check(), "invalid operator")
	}
	t.Setenv("SUDO_UID", "")
	var steps []string
	f.clearenv = func() { steps = append(steps, "clear") }
	f.setenv = func(key, value string) error {
		steps = append(steps, key+"="+value)
		return nil
	}
	f.chdir = func(path string) error { steps = append(steps, path); return nil }
	f.umask = func(mask int) int { steps = append(steps, fmt.Sprintf("%#o", mask)); return 0 }
	f.checkBase = func(path string) error { steps = append(steps, path); return nil }
	f.checkKit = func() error { steps = append(steps, "kit"); return nil }
	f.landlockABI = func() (uintptr, error) { steps = append(steps, "abi"); return 3, nil }
	var kvmFD int
	f.ioctl = func(fd int, op uint) (int, error) {
		kvmFD = fd
		steps = append(steps, "kvm")
		require.Equal(t, uint(0xae00), op)
		require.True(t, os.SameFile(statFile(t, f.kvm), statFile(t, "/proc/self/fd/"+strconv.Itoa(fd))))
		return 12, nil
	}
	var out bytes.Buffer
	require.NoError(t, f.run([]string{"host", "check"}, -1, &out))
	require.Equal(t, []string{"clear", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "/", "022", f.base, "kit", "abi", "kvm"}, steps)
	var cfg fcnet.Config
	require.NoError(t, json.Unmarshal(out.Bytes(), &cfg))
	require.Zero(t, cfg)
	var st unix.Stat_t
	require.ErrorIs(t, unix.Fstat(kvmFD, &st), unix.EBADF)
	f.ioctl = func(int, uint) (int, error) { return 11, nil }
	require.ErrorContains(t, check(), "KVM API version 11")
	require.NoError(t, os.Remove(f.kvm))
	require.ErrorIs(t, check(), os.ErrNotExist)
	f.landlockABI = func() (uintptr, error) { return 0, unix.ENOSYS }
	require.ErrorIs(t, check(), unix.ENOSYS)
	require.NoError(t, os.Remove(f.cgroups+"/cgroup.controllers"))
	require.ErrorContains(t, check(), "cgroup v2 required")
	f.checkKit = func() error { return unix.EPERM }
	require.ErrorIs(t, check(), unix.EPERM)
	f.checkBase = func(string) error { return unix.EACCES }
	require.ErrorIs(t, check(), unix.EACCES)
	f.chdir = func(string) error { return unix.ENOTDIR }
	require.ErrorIs(t, check(), unix.ENOTDIR)
	f.setenv = func(string, string) error { return unix.EINVAL }
	require.ErrorIs(t, check(), unix.EINVAL)
}

func TestLauncherRejectsInvalidRequestsBeforeReservation(t *testing.T) {
	f := newJail(t)
	require.ErrorIs(t, f.run([]string{"host", "launch"}, -1, io.Discard), unix.EBADF)
	_, err := f.invoke(t, "unknown")
	require.ErrorContains(t, err, "unsupported launcher")
	f.req.CPUs = 0
	_, err = f.invoke(t, "launch")
	require.ErrorContains(t, err, "invalid microVM size")
	f.flock = func(int, int) error { return unix.ENOLCK }
	_, err = f.invoke(t, "remove")
	require.ErrorIs(t, err, unix.ENOLCK)
	f.base += "/missing"
	_, err = f.invoke(t, "remove")
	require.ErrorIs(t, err, os.ErrNotExist)
	f.req.Token = "../escape"
	_, err = f.invoke(t, "remove")
	require.ErrorContains(t, err, "invalid jail identity")
	require.NoDirExists(t, f.dir)
}

func TestLauncherLifecycle(t *testing.T) {
	for _, tc := range []struct {
		action  string
		mode    os.FileMode
		network bool
	}{
		{"prepare", 0600, false},
		{"launch", 0640, true},
		{"launch", 0660, false},
	} {
		t.Run(fmt.Sprintf("%s-%o", tc.action, tc.mode), func(t *testing.T) {
			f := newJail(t)
			f.req.ReadOnly = tc.mode == 0640
			f.req.Network = tc.network
			require.NoError(t, f.disk.Chmod(tc.mode))
			if tc.action == "prepare" {
				require.NoError(t, f.disk.Truncate(0))
			}
			lock, err := os.Open(f.base)
			require.NoError(t, err)
			defer lock.Close()
			uid := f.req.UID()
			owner := os.Geteuid()
			var mounts []uintptr
			var bound string
			f.mount = func(source, target, kind string, flags uintptr, data string) error {
				require.Equal(t, host.Marker(owner, f.req.ID, f.req.Token), mustReadFile(t, f.dir+"/owner"))
				reserved, err := os.Readlink(f.reservation)
				require.NoError(t, err)
				require.Equal(t, f.req.ID, reserved)
				require.Equal(t, f.root+"/disk", target)
				require.Empty(t, kind)
				require.Empty(t, data)
				if len(mounts) == 0 {
					bound = source
					require.True(t, os.SameFile(statFile(t, source), statFile(t, f.disk.Name())))
				} else {
					require.Empty(t, source)
				}
				mounts = append(mounts, flags)
				return nil
			}
			var drive string
			if tc.action == "prepare" {
				f.chown = func(path string, user, group int) error {
					require.Equal(t, f.root+"/empty", path)
					require.Zero(t, statFile(t, path).Size())
					require.Equal(t, uid, user)
					require.Equal(t, uid, group)
					drive = "/empty"
					return nil
				}
			} else {
				drive = "/disk"
			}
			var want fcnet.Config
			if tc.network {
				want = fcnet.Config{TAP: "fc0", Namespace: "/private/ns", MAC: "02:00:00:00:00:01"}
				f.req.Ports = []string{"80/tcp"}
				f.createNetwork = func(ctx context.Context, id string, user int, ports []string) (fcnet.Config, error) {
					require.Equal(t, f.req.ID, id)
					require.Equal(t, uid, user)
					require.Equal(t, f.req.Ports, ports)
					return want, nil
				}
			}
			var published []string
			f.publish = func(ctx context.Context, path string, op, user int) error {
				require.ErrorIs(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
				require.Equal(t, owner, op)
				require.Equal(t, uid, user)
				require.FileExists(t, f.kit+"/args")
				published = append(published, path)
				return nil
			}
			got, err := f.invoke(t, tc.action)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, []string{f.root + "/api.sock", f.root + "/guest.sock"}, published)
			require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_UN))
			// The helper closes its received duplicate, not the caller's descriptor.
			require.NoFileExists(t, bound)
			_, err = f.disk.Stat()
			require.NoError(t, err)
			flags := []uintptr{unix.MS_BIND}
			if f.req.ReadOnly {
				flags = append(flags, unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC)
			}
			require.Equal(t, flags, mounts)
			require.Equal(t, "kit/kernel", mustReadFile(t, f.root+"/kernel"))
			require.Equal(t, "kit/initramfs", mustReadFile(t, f.root+"/initramfs"))
			var config map[string]any
			require.NoError(t, json.Unmarshal([]byte(mustReadFile(t, f.root+"/config.json")), &config))
			require.Equal(t, map[string]any{"vcpu_count": float64(2), "mem_size_mib": float64(257)}, config["machine-config"])
			require.Equal(t, []any{map[string]any{"path_on_host": drive, "drive_id": "rootfs", "is_root_device": false, "is_read_only": f.req.ReadOnly, "cache_type": "Writeback"}}, config["drives"])
			args := mustReadFile(t, f.kit+"/args")
			require.Contains(t, args, "--id\n"+f.req.ID+"\n--exec-file\n"+f.kit+"/firecracker\n")
			require.Contains(t, args, fmt.Sprintf("--uid\n%d\n--gid\n%d\n--chroot-base-dir\n%s\n--new-pid-ns\n", uid, uid, f.base))
			require.Contains(t, args, "--cgroup-version\n2\n--parent-cgroup\nopensbx\n--cgroup\nmemory.max=403701760\n--cgroup\ncpu.max=200000 100000\n")
			require.Contains(t, args, "--\n--api-sock\n/api.sock\n--config-file\n/config.json\n")
			if tc.network {
				require.Contains(t, args, "--netns\n"+want.Namespace+"\n")
				require.Equal(t, []any{map[string]any{"iface_id": "eth0", "host_dev_name": want.TAP, "guest_mac": want.MAC}}, config["network-interfaces"])
			} else {
				require.NotContains(t, args, "--netns")
				require.NotContains(t, config, "network-interfaces")
			}
			f.checkKit = func() error { return errors.New("missing installation") }
			_, err = f.invoke(t, "remove")
			require.NoError(t, err)
			require.NoDirExists(t, f.dir)
			_, err = os.Lstat(f.reservation)
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = f.invoke(t, "remove")
			require.NoError(t, err)
		})
	}
}

func TestLaunchReservations(t *testing.T) {
	f := newJail(t)
	require.NoError(t, os.Mkdir(f.networks+"/"+f.req.ID, 0700))
	_, err := f.invoke(t, "launch")
	require.ErrorContains(t, err, "cannot reserve")
	require.NoDirExists(t, f.dir)
	require.NoError(t, os.Remove(f.networks+"/"+f.req.ID))
	require.NoError(t, os.Remove(f.base+"/firecracker"))
	_, err = f.invoke(t, "launch")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.Mkdir(f.base+"/firecracker", 0700))
	require.NoError(t, os.Symlink("other-jail", f.reservation))
	_, err = f.invoke(t, "launch")
	require.ErrorIs(t, err, os.ErrExist)
	require.FileExists(t, f.dir+"/owner")
	_, err = f.invoke(t, "remove")
	require.NoError(t, err)
	link, err := os.Readlink(f.reservation)
	require.NoError(t, err)
	require.Equal(t, "other-jail", link)
	require.NoError(t, f.disk.Close())
	_, err = f.launch(t.Context(), f.req, os.Geteuid(), false, f.disk)
	require.ErrorIs(t, err, unix.EBADF)
}

func TestReserveJailCannotReplaceConcurrentOwner(t *testing.T) {
	f := newJail(t)
	stage := f.base + "/firecracker/.launch-private"
	require.ErrorIs(t, f.reserveJail(stage, f.dir, f.req, os.Geteuid()), os.ErrNotExist)
	require.NoError(t, os.Mkdir(stage, 0700))
	require.NoError(t, os.Mkdir(f.dir, 0700))
	require.NoError(t, os.WriteFile(f.dir+"/owner", []byte("other"), 0600))
	require.ErrorIs(t, f.reserveJail(stage, f.dir, f.req, os.Geteuid()), os.ErrExist)
	require.Equal(t, "other", mustReadFile(t, f.dir+"/owner"))
	_, err := os.Lstat(f.reservation)
	require.ErrorIs(t, err, os.ErrNotExist)
	f.mount = nil
	require.ErrorIs(t, f.bindDisk(f.root+"/disk", f.disk, false), os.ErrNotExist)
}

func TestRemovalRequiresProofAtEveryRetry(t *testing.T) {
	f := newJail(t)
	f.unmount = nil
	f.removeNetwork = nil
	remove := func() error {
		_, err := f.invoke(t, "remove")
		return err
	}
	require.NoError(t, os.WriteFile(f.reservation, nil, 0600))
	require.ErrorIs(t, remove(), unix.EINVAL)
	require.NoError(t, os.Remove(f.reservation))
	require.NoError(t, os.Symlink(f.req.ID, f.reservation))
	require.ErrorContains(t, remove(), "orphaned")
	require.NoError(t, os.MkdirAll(f.root, 0700))
	require.ErrorContains(t, remove(), "unrelated jail")
	require.NoError(t, os.WriteFile(f.dir+"/owner", []byte(host.Marker(os.Geteuid(), f.req.ID, f.req.Token)), 0600))
	token := f.req.Token
	f.req.Token = strings.Repeat("c", 32)
	require.ErrorContains(t, remove(), "unrelated jail")
	f.req.Token = token
	require.NoError(t, os.Symlink(f.cg, f.cg))
	require.ErrorIs(t, remove(), unix.ELOOP)
	require.NoError(t, os.Remove(f.cg))
	require.NoError(t, os.Mkdir(f.cg, 0700))
	kill := f.cg + "/cgroup.kill"
	require.NoError(t, os.Mkdir(kill, 0700))
	require.ErrorIs(t, remove(), unix.EISDIR)
	require.NoError(t, os.Remove(kill))
	require.NoError(t, os.WriteFile(kill, nil, 0600))
	require.ErrorContains(t, remove(), "remove VMM cgroup")
	require.Equal(t, "1", mustReadFile(t, kill))
	// A real cgroup allows rmdir while its virtual control files still exist.
	var steps []string
	f.removePath = func(path string) error {
		require.Equal(t, f.cg, path)
		require.Equal(t, "1", mustReadFile(t, kill))
		steps = append(steps, "cgroup")
		require.NoError(t, os.Remove(kill))
		return os.Remove(path)
	}
	f.unmount = func(path string, flags int) error {
		require.Equal(t, f.root+"/disk", path)
		require.Equal(t, unix.UMOUNT_NOFOLLOW, flags)
		require.NoDirExists(t, f.cg)
		steps = append(steps, "disk")
		return unix.EBUSY
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := f.remove(ctx, f.req, os.Geteuid())
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, unix.EBUSY)
	require.Equal(t, []string{"cgroup", "disk"}, steps)
	require.FileExists(t, f.dir+"/owner")
	link, err := os.Readlink(f.reservation)
	require.NoError(t, err)
	require.Equal(t, f.req.ID, link)
	f.unmount = func(string, int) error { return unix.ENOENT }
	f.removeNetwork = func(_ context.Context, id string) error {
		require.Equal(t, f.req.ID, id)
		return unix.EPERM
	}
	require.ErrorContains(t, remove(), "remove VMM network")
	require.DirExists(t, f.root)
	require.FileExists(t, f.dir+"/owner")
	f.removeNetwork = func(context.Context, string) error { return nil }
	f.removePath = func(path string) error {
		require.Equal(t, f.reservation, path)
		return unix.EACCES
	}
	require.ErrorIs(t, remove(), unix.EACCES)
	require.NoError(t, os.Remove(f.reservation))
	require.NoError(t, os.WriteFile(f.reservation, nil, 0600))
	require.ErrorIs(t, remove(), unix.EINVAL)
	require.FileExists(t, f.dir+"/owner")
	require.NoError(t, os.Remove(f.reservation))
	require.NoError(t, remove())
	require.NoDirExists(t, f.dir)
}

func TestLaunchFailureRetainsProofForRecovery(t *testing.T) {
	for _, stage := range []string{"bind", "remount", "empty", "chown", "asset", "network", "config", "jailer", "permissions", "guest socket"} {
		t.Run(stage, func(t *testing.T) {
			f := newJail(t)
			action := "launch"
			switch stage {
			case "bind", "remount":
				f.req.ReadOnly = true
				require.NoError(t, f.disk.Chmod(0640))
				f.mount = func(_, _, _ string, flags uintptr, _ string) error {
					if stage == "bind" || flags&unix.MS_REMOUNT != 0 {
						return unix.EPERM
					}
					return nil
				}
			case "empty", "chown":
				action = "prepare"
				require.NoError(t, f.disk.Chmod(0600))
				if stage == "empty" {
					f.mount = func(_, _, _ string, _ uintptr, _ string) error { return os.Mkdir(f.root+"/empty", 0700) }
				} else {
					f.chown = func(string, int, int) error { return unix.EPERM }
				}
			case "asset":
				require.NoError(t, os.Remove(f.kit+"/initramfs"))
			case "network", "config":
				f.req.Network = true
				f.createNetwork = func(context.Context, string, int, []string) (fcnet.Config, error) {
					if stage == "network" {
						return fcnet.Config{}, unix.EPERM
					}
					return fcnet.Config{}, os.Mkdir(f.root+"/config.json", 0700)
				}
			case "jailer":
				require.NoError(t, os.Remove(f.kit+"/jailer"))
			case "permissions":
				require.NoError(t, os.WriteFile(f.kit+"/jailer", []byte("#!/bin/sh\n/bin/mv \"${0%/*}/../firecracker/$2/root\" \"${0%/*}/displaced\"\n"), 0700))
			case "guest socket":
				f.publish = func(_ context.Context, path string, _, _ int) error {
					if path == f.root+"/guest.sock" {
						return unix.EPERM
					}
					return nil
				}
			}
			_, err := f.invoke(t, action)
			require.Error(t, err)
			require.Equal(t, host.Marker(os.Geteuid(), f.req.ID, f.req.Token), mustReadFile(t, f.dir+"/owner"))
			link, err := os.Readlink(f.reservation)
			require.NoError(t, err)
			require.Equal(t, f.req.ID, link)
			staging, err := filepath.Glob(f.base + "/firecracker/.launch-*")
			require.NoError(t, err)
			require.Empty(t, staging)
			_, err = f.invoke(t, "remove")
			require.NoError(t, err)
			require.NoDirExists(t, f.dir)
		})
	}
}
