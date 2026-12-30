//go:build linux

package guest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestMountRejectsSymlinkTargetBeforeMounting(t *testing.T) {
	parent := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(parent, "target")
	require.NoError(t, os.Symlink(outside, target))

	b := linuxBoot()
	b.mountFS = nil
	err := b.mount("source", target, "ext4", 0, "")
	require.ErrorContains(t, err, "unsafe mount target")
	entries, readErr := os.ReadDir(outside)
	require.NoError(t, readErr)
	require.Empty(t, entries)
}

func TestMountCreatesTargetAndReportsMountFailure(t *testing.T) {
	target := filepath.Join(t.TempDir(), "mountpoint")
	b := linuxBoot()
	b.mountFS = func(string, string, string, uintptr, string) error { return unix.EPERM }
	err := b.mount("source", target, "ext4", 0, "")
	require.ErrorIs(t, err, unix.EPERM)
	require.ErrorContains(t, err, "mount "+target)
	info, statErr := os.Stat(target)
	require.NoError(t, statErr)
	require.True(t, info.IsDir())
}

func TestAgentConfigureRejectsInvalidConfigBeforeSystemSetup(t *testing.T) {
	a := &agent{}
	err := a.configure(gp.Config{WorkingDir: "relative"})
	require.ErrorContains(t, err, "invalid OCI working directory")
	require.Nil(t, a.cgroup)
	require.Empty(t, a.config)
}

func TestVolumesMountInsideGuestBeforeWorkloads(t *testing.T) {
	f := newBootFixture(t)
	cfg := gp.Config{Mounts: []sandbox.Mount{
		{Volume: "cache", Destination: "/root/.npm"},
		{Volume: "cache", Version: "snapshot", ReadOnly: true, Destination: "/opt/path/current"},
	}}
	f.stat = func(path string) (os.FileInfo, error) {
		require.Contains(t, []string{"/dev/vda", "/dev/vdb", "/dev/vdc"}, path)
		return nil, nil
	}
	require.NoError(t, f.configure(&f.agent, cfg))
	require.Equal(t, []bootMount{
		{"/dev/vdb", rootfs + "/root/.npm", "ext4", unix.MS_NODEV | unix.MS_NOSUID, ""},
		{"/dev/vdc", rootfs + "/opt/path/current", "ext4", unix.MS_NODEV | unix.MS_NOSUID | unix.MS_RDONLY, ""},
	}, f.mounts[5:7])
	require.DirExists(t, f.dir+rootfs+"/root/.npm")
	require.DirExists(t, f.dir+rootfs+"/opt/path/current")
	cfg.Security = bootConfig().Security
	require.ErrorIs(t, validateConfig(cfg), sandbox.ErrInvalidInput)
	cfg.Mounts = cfg.Mounts[1:]
	require.NoError(t, validateConfig(cfg))
	for _, bad := range []string{"/etc/home", "/root/../etc", "/proc", "/dev/shm", "/", "relative"} {
		cfg.Mounts[0].Destination = bad
		require.ErrorIs(t, new(agent).configure(cfg), sandbox.ErrInvalidInput)
	}
}

func TestVolumeTargetsCannotFollowImageSymlinks(t *testing.T) {
	for _, link := range []string{"/root", "/root/.npm"} {
		f := newBootFixture(t)
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Dir(f.dir+rootfs+link), 0755))
		require.NoError(t, os.Symlink(outside, f.dir+rootfs+link))
		err := f.configure(&f.agent, gp.Config{Mounts: []sandbox.Mount{{Volume: "cache", Destination: "/root/.npm"}}})
		require.ErrorContains(t, err, "unsafe volume target")
		require.NoDirExists(t, outside+"/.npm")
		require.NotContains(t, f.steps, "namespace")
	}
	for _, fail := range []string{"mkdir /rootfs/root", "mount /rootfs/root/.npm", "missing guest volume"} {
		f := newBootFixture(t)
		f.fail = fail
		f.stat = func(path string) (os.FileInfo, error) {
			if path == "/dev/vdb" && fail == "missing guest volume" {
				return nil, os.ErrNotExist
			}
			return nil, nil
		}
		err := f.configure(&f.agent, gp.Config{Mounts: []sandbox.Mount{{Volume: "cache", Destination: "/root/.npm"}}})
		require.Error(t, err)
		require.NotContains(t, f.steps, "namespace")
	}
}

type bootMount struct {
	source, target, kind string
	flags                uintptr
	data                 string
}

type bootFixture struct {
	bootOps
	dir    string
	fail   string
	steps  []string
	mounts []bootMount
	nodes  map[string]int
	root   *os.Root
	probe  *identity
	agent  agent
}

// Use a private directory for ordinary filesystem operations. Device nodes
// are regular files, and no mount, network or namespace syscall runs.
func newBootFixture(t *testing.T) *bootFixture {
	t.Helper()
	f := &bootFixture{dir: t.TempDir(), nodes: make(map[string]int)}
	step := func(name string) error {
		f.steps = append(f.steps, name)
		if name == f.fail {
			return unix.EIO
		}
		return nil
	}
	now := time.Unix(0, 0)
	f.bootOps = bootOps{
		mkdir: func(path string, mode os.FileMode) error {
			if err := step("mkdir " + path); err != nil {
				return err
			}
			return os.Mkdir(f.dir+path, mode)
		},
		lstat: func(path string) (os.FileInfo, error) { return os.Lstat(f.dir + path) },
		mountFS: func(src, target, kind string, flags uintptr, data string) error {
			f.mounts = append(f.mounts, bootMount{src, target, kind, flags, data})
			if flags&unix.MS_REMOUNT != 0 {
				return step("remount " + target)
			}
			return step("mount " + target)
		},
		readFile: func(path string) ([]byte, error) {
			require.Equal(t, "/sys/class/block/vda/size", path)
			return []byte("4096\n"), nil
		},
		stat: func(path string) (os.FileInfo, error) {
			require.Equal(t, "/dev/vda", path)
			return nil, nil
		},
		now:   func() time.Time { return now },
		sleep: func(d time.Duration) { now = now.Add(d) },
		mknod: func(path string, mode uint32, dev int) error {
			require.Equal(t, uint32(unix.S_IFCHR|0666), mode)
			if err := step("mknod"); err != nil {
				return err
			}
			f.nodes[path] = dev
			return os.WriteFile(f.dir+path, nil, 0600)
		},
		chmod: func(path string, mode os.FileMode) error {
			require.Equal(t, os.FileMode(0666), mode)
			require.Contains(t, f.nodes, path)
			return step("chmod")
		},
		symlink: func(to, path string) error {
			if err := step("symlink"); err != nil {
				return err
			}
			return os.Symlink(to, f.dir+path)
		},
		command: func(path string, args ...string) *exec.Cmd {
			require.Equal(t, "/bin/busybox", path)
			if step(strings.Join(args, " ")) != nil {
				return exec.Command("/bin/false")
			}
			return exec.Command("/bin/true")
		},
		writeFile: func(path string, data []byte, mode os.FileMode) error {
			if err := step("write " + path); err != nil {
				return err
			}
			return os.WriteFile(f.dir+path, data, mode)
		},
		open: func(path string) (*os.File, error) {
			if err := step("open " + path); err != nil {
				return nil, err
			}
			return os.Open(f.dir + path)
		},
		openRoot: func(path string) (*os.Root, error) {
			if err := step("openRoot " + path); err != nil {
				return nil, err
			}
			var err error
			f.root, err = os.OpenRoot(f.dir + path)
			return f.root, err
		},
		startNamespace: func(a *agent) error {
			require.Same(t, &f.agent, a)
			require.Equal(t, a.config.Security.PIDs > 0, a.cgroup != nil)
			return step("namespace")
		},
		start: func(a *agent, cmd *exec.Cmd, req gp.Frame) (*identity, error) {
			require.Same(t, &f.agent, a)
			require.Equal(t, gp.Frame{Kind: "probe"}, req)
			require.Equal(t, []string{"/proc/self/exe", "launch"}, cmd.Args)
			if err := step("launcher"); err != nil {
				return nil, err
			}
			cmd.Path = "/bin/true"
			if step("probe") != nil {
				cmd.Path = "/bin/false"
			}
			fd, err := unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			require.NoError(t, err)
			f.probe = &identity{fd: fd}
			return f.probe, cmd.Start()
		},
	}
	t.Cleanup(func() {
		if f.agent.cgroup != nil {
			f.agent.cgroup.Close()
		}
		if f.probe != nil {
			f.probe.close()
		}
	})
	return f
}

func bootConfig() gp.Config {
	return gp.Config{
		User: "1001:42", Address: "192.0.2.2/24", Gateway: "192.0.2.1", DNS: "192.0.2.3",
		Security: sandbox.SecurityPolicy{ReadOnly: true, TmpMiB: 64, PIDs: 87},
	}
}

func TestBootConfiguresGuestBeforeIsolationProbe(t *testing.T) {
	f := newBootFixture(t)
	cfg := bootConfig()
	require.NoError(t, f.configure(&f.agent, cfg))
	require.Equal(t, cfg, f.agent.config)
	require.Equal(t, credentials{UID: 1001, GID: 42, Home: "/"}, f.agent.user)
	require.Equal(t, f.dir+"/cgroup/workload", f.agent.cgroup.Name())
	require.Equal(t, []string{"namespace", "launcher", "probe"}, f.steps[len(f.steps)-3:])
	require.Equal(t, -1, f.probe.fd)
	_, err := f.root.Stat(".")
	require.ErrorIs(t, err, os.ErrClosed)

	const ro = unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY | pseudo
	require.Equal(t, []bootMount{
		{"proc", "/proc", "proc", pseudo, ""},
		{"sysfs", "/sys", "sysfs", pseudo, ""},
		{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, ""},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "mode=620,ptmxmode=0666"},
		{"/dev/vda", "/rootfs", "ext4", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_RDONLY, ""},
		{"/resolver", "/rootfs/etc/resolv.conf", "", unix.MS_BIND, ""},
		{"", "/rootfs/etc/resolv.conf", "", ro, ""},
		{"tmpfs", "/rootfs/dev", "tmpfs", unix.MS_NOSUID | unix.MS_NOEXEC, "size=4m,mode=755"},
		{"/dev/pts", "/rootfs/dev/pts", "", unix.MS_BIND, ""},
		{"tmpfs", "/rootfs/dev/shm", "tmpfs", pseudo, "size=64m,mode=1777"},
		{"sysfs", "/rootfs/sys", "sysfs", pseudo | unix.MS_RDONLY, ""},
		{"tmpfs", "/rootfs/tmp", "tmpfs", pseudo, "size=64m,mode=1777"},
		{"cgroup2", "/cgroup", "cgroup2", pseudo, ""},
		{"/cgroup/workload", "/rootfs/sys/fs/cgroup", "", unix.MS_BIND, ""},
		{"", "/rootfs/sys/fs/cgroup", "", ro, ""},
	}, f.mounts)
	require.Len(t, f.nodes, 6)
	require.Equal(t, int(unix.Mkdev(1, 3)), f.nodes["/rootfs/dev/null"])
	require.Equal(t, int(unix.Mkdev(5, 0)), f.nodes["/rootfs/dev/tty"])
	for name, target := range map[string]string{"ptmx": "pts/ptmx", "fd": "/proc/self/fd", "stdin": "fd/0", "stdout": "fd/1", "stderr": "fd/2"} {
		got, err := os.Readlink(f.dir + "/rootfs/dev/" + name)
		require.NoError(t, err)
		require.Equal(t, target, got)
	}
	for path, want := range map[string]string{
		"/resolver": "nameserver 192.0.2.3\n", "/rootfs/etc/resolv.conf": "",
		"/cgroup/cgroup.subtree_control": "+pids", "/cgroup/workload/pids.max": "87",
	} {
		data, err := os.ReadFile(f.dir + path)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
}

func TestBootStopsAtFirstFailure(t *testing.T) {
	for _, tc := range []struct{ step, unsupported string }{
		{"mkdir /proc", ""}, {"mount /sys", ""}, {"mount /rootfs", ""}, {"openRoot /rootfs", ""},
		{"ip link set lo up", ""}, {"ip addr add 192.0.2.2/24 dev eth0", ""}, {"ip link set eth0 up", ""},
		{"ip route add default via 192.0.2.1 dev eth0", ""}, {"mkdir /rootfs/etc", ""},
		{"write /rootfs/etc/resolv.conf", ""}, {"write /resolver", ""}, {"mount /rootfs/etc/resolv.conf", ""},
		{"remount /rootfs/etc/resolv.conf", ""}, {"mount /rootfs/dev", ""}, {"mknod", ""}, {"chmod", ""},
		{"mount /rootfs/dev/pts", ""}, {"symlink", ""}, {"mount /rootfs/dev/shm", ""},
		{"mount /rootfs/sys", ""}, {"mkdir /rootfs/proc", ""}, {"mount /rootfs/tmp", "bounded tmp"},
		{"mount /cgroup", "pids cgroup"}, {"write /cgroup/cgroup.subtree_control", "pids cgroup"},
		{"mkdir /cgroup/workload", "pids cgroup"}, {"write /cgroup/workload/pids.max", "pids cgroup"},
		{"mount /rootfs/sys/fs/cgroup", "pids cgroup"}, {"remount /rootfs/sys/fs/cgroup", "pids cgroup"},
		{"open /cgroup/workload", "pids cgroup"}, {"namespace", "workload PID namespace"},
		{"launcher", "guest launcher"}, {"probe", "guest isolation probe"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := newBootFixture(t)
			f.fail = tc.step
			err := f.configure(&f.agent, bootConfig())
			require.Error(t, err)
			require.Equal(t, tc.step, f.steps[len(f.steps)-1])
			if tc.unsupported != "" {
				require.ErrorIs(t, err, sandbox.ErrUnsupported)
				require.ErrorContains(t, err, tc.unsupported)
			}
			if f.root != nil {
				_, err := f.root.Stat(".")
				require.ErrorIs(t, err, os.ErrClosed)
			}
			if f.probe != nil {
				require.Equal(t, -1, f.probe.fd)
			}
		})
	}
}

func TestBootWaitsForUsableDiskAndHonorsDeadline(t *testing.T) {
	f := newBootFixture(t)
	sizes := []string{"0\n", "2048\n", "2048\n"}
	f.readFile = func(string) ([]byte, error) {
		size := sizes[0]
		sizes = sizes[1:]
		return []byte(size), nil
	}
	f.stat = func(string) (os.FileInfo, error) {
		if len(sizes) == 1 {
			return nil, os.ErrNotExist
		}
		return nil, nil
	}
	start := f.now()
	require.NoError(t, f.configure(&f.agent, gp.Config{}))
	require.Equal(t, 2*time.Millisecond, f.now().Sub(start))
	require.Equal(t, bootMount{"/dev/vda", rootfs, "ext4", unix.MS_NODEV | unix.MS_NOSUID, ""}, f.mounts[4])
	require.Nil(t, f.agent.cgroup)
	require.Contains(t, f.steps, "ip link set lo up")
	require.NotContains(t, f.steps, "mount /rootfs/tmp")

	missing := newBootFixture(t)
	missing.readFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	require.ErrorContains(t, missing.mountSystem(false), "missing guest root disk")
	require.Equal(t, 5*time.Second, missing.now().Sub(start))
	require.Len(t, missing.mounts, 4)
}

func TestBootRejectsUnknownUserBeforeNetwork(t *testing.T) {
	f := newBootFixture(t)
	require.ErrorContains(t, f.configure(&f.agent, gp.Config{User: "missing"}), "unknown OCI user")
	require.NotContains(t, f.steps, "ip link set lo up")
}

func TestBootResolverProtectsImageLinks(t *testing.T) {
	for _, name := range []string{"etc symlink", "resolver symlink", "resolver hardlink", "no DNS"} {
		t.Run(name, func(t *testing.T) {
			f := newBootFixture(t)
			c := bootConfig()
			c.Gateway = ""
			etc := f.dir + "/rootfs/etc"
			require.NoError(t, os.Mkdir(f.dir+rootfs, 0755))
			protected := f.dir + "/protected"
			require.NoError(t, os.WriteFile(protected, []byte("original"), 0600))
			if name != "etc symlink" {
				require.NoError(t, os.Mkdir(etc, 0755))
			}
			switch name {
			case "etc symlink":
				require.NoError(t, os.Symlink(f.dir, etc))
			case "resolver symlink":
				require.NoError(t, os.Symlink(protected, etc+"/resolv.conf"))
			case "resolver hardlink":
				require.NoError(t, os.Link(protected, etc+"/resolv.conf"))
			case "no DNS":
				c.DNS = ""
			}
			err := f.network(c)
			require.Equal(t, []string{"ip link set lo up", "ip addr add 192.0.2.2/24 dev eth0", "ip link set eth0 up"}, f.steps[:3])
			if strings.HasSuffix(name, "symlink") {
				require.ErrorContains(t, err, "unsafe")
			} else {
				require.NoError(t, err)
			}
			if name == "resolver hardlink" {
				require.Len(t, f.mounts, 2)
			} else {
				require.Empty(t, f.mounts)
			}
			data, err := os.ReadFile(protected)
			require.NoError(t, err)
			require.Equal(t, "original", string(data))
		})
	}
}
