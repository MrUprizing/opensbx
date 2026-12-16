package probe

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestKitTrustRejectsReplaceablePaths(t *testing.T) {
	trusted := installation(unix.Lstat).trusted
	dir := t.TempDir()
	link := dir + "/kernel"
	require.NoError(t, os.Symlink("/usr", link))
	require.Error(t, trusted(link, unix.S_IFDIR, false))
	require.Error(t, trusted("/usr", unix.S_IFREG, false))
	require.Error(t, trusted("/tmp", unix.S_IFDIR, false))
	require.NoError(t, trusted("/", unix.S_IFDIR, false))
	if os.Geteuid() != 0 {
		require.Error(t, trusted(dir, unix.S_IFDIR, false))
	}
}

func TestInstallationChecksRejectUnavailableOrUntrustedTrees(t *testing.T) {
	// These checks inspect fixed host installation paths; the test must remain
	// read-only and must not create or modify anything under those paths.
	helperErr := CheckHelper()
	kitErr := CheckKit()
	if helperErr != nil {
		require.Error(t, kitErr)
	}
	require.Error(t, CheckJailBase(t.TempDir()))
}

func TestCheckCannotReportReadyWithoutHostTools(t *testing.T) {
	// An empty search path stops even a fully installed host before KVM access.
	t.Setenv("PATH", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	version, err := Check(ctx)
	require.Error(t, err)
	require.Empty(t, version)
}

func TestLandlockABIReportsHostSupport(t *testing.T) {
	abi, err := LandlockABI()
	if err == nil {
		require.GreaterOrEqual(t, abi, uintptr(3))
	} else {
		require.ErrorContains(t, err, "Landlock ABI 3")
	}
}

func TestMachineConfigUsesEvenMemoryAndOmitsUnavailableHugePages(t *testing.T) {
	even := MachineConfig(2, 512)
	require.Equal(t, 2, even["vcpu_count"])
	require.Equal(t, int64(512), even["mem_size_mib"])
	odd := MachineConfig(1, 513)
	require.Equal(t, 1, odd["vcpu_count"])
	require.NotContains(t, odd, "huge_pages")
}

func TestTrustedRejectsUnsafePermissionsAndTypes(t *testing.T) {
	trusted := installation(unix.Lstat).trusted
	require.Error(t, trusted("/dev/null", unix.S_IFREG, false))
	require.Error(t, trusted("/proc/self/status", unix.S_IFREG, true))
}

func kitTree(t *testing.T) installation {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(root+Dir, 0755))
	for _, file := range []string{"host", "firecracker", "jailer"} {
		require.NoError(t, os.WriteFile(root+Dir+"/"+file, nil, 0755))
	}
	for _, file := range []string{"kernel", "initramfs", "rootfs-initramfs"} {
		require.NoError(t, os.WriteFile(root+Dir+"/"+file, nil, 0644))
	}
	for _, dir := range []string{"uids", "firecracker"} {
		require.NoError(t, os.MkdirAll(root+"/srv/jails/"+dir, 0755))
	}
	return func(path string, st *unix.Stat_t) error {
		err := unix.Lstat(root+path, st)
		st.Uid = 0 // Model a root-owned installation even on unprivileged CI.
		return err
	}
}

func TestInstallationTrustChain(t *testing.T) {
	tree := kitTree(t)
	require.NoError(t, tree.checkJailBase("/srv/jails"))
	require.NoError(t, tree.checkKit())
	for _, tc := range []struct {
		path string
		mode uint32
		uid  uint32
	}{
		{"/usr/local/lib", unix.S_IFDIR | 0775, 0},
		{"/usr/local/lib/opensbx", unix.S_IFLNK | 0755, 0},
		{Helper, unix.S_IFREG | 0755, 1000},
		{Dir + "/jailer", unix.S_IFREG | 0754, 0},
		{Dir + "/firecracker", unix.S_IFREG | 04755, 0},
		{Dir + "/rootfs-initramfs", unix.S_IFREG | 0666, 0},
	} {
		unsafe := installation(func(path string, st *unix.Stat_t) error {
			if path == tc.path {
				st.Mode, st.Uid = tc.mode, tc.uid
				return nil
			}
			return tree(path, st)
		})
		require.ErrorContains(t, unsafe.checkKit(), tc.path)
		if tc.path == Dir+"/rootfs-initramfs" {
			require.NoError(t, unsafe.checkHelper(), "cleanup only needs the trusted helper")
		}
	}
}

func TestLandlockMinimumABI(t *testing.T) {
	_, err := checkABI(0, unix.ENOSYS)
	require.ErrorIs(t, err, unix.ENOSYS)
	_, err = checkABI(2, 0)
	require.ErrorContains(t, err, "got 2")
	for _, abi := range []uintptr{3, 6} {
		got, err := checkABI(abi, 0)
		require.NoError(t, err)
		require.Equal(t, abi, got)
	}
}

func TestMachineConfigHugePageModes(t *testing.T) {
	path := t.TempDir() + "/enabled"
	require.NotContains(t, machineConfig(1, 512, path), "huge_pages")
	for _, mode := range []string{"[always] madvise never", "always [madvise] never", "always madvise [never]"} {
		require.NoError(t, os.WriteFile(path, []byte(mode), 0600))
		cfg := machineConfig(1, 512, path)
		if mode == "always madvise [never]" {
			require.NotContains(t, cfg, "huge_pages")
		} else {
			require.Equal(t, "Transparent", cfg["huge_pages"])
		}
		require.NotContains(t, machineConfig(1, 513, path), "huge_pages")
	}
}

func TestHostPrerequisites(t *testing.T) {
	var paths, tools, commands []string
	var kvm *os.File
	h := host{
		platform: "linux/arm64", uid: 1000, kit: kitTree(t),
		landlock: func() (uintptr, error) { return 3, nil },
		stat: func(path string) (os.FileInfo, error) {
			paths = append(paths, path)
			return nil, nil
		},
		lookPath: func(name string) (string, error) {
			tools = append(tools, name)
			return "/usr/bin/" + name, nil
		},
		openFile: func(path string, flags int, mode os.FileMode) (*os.File, error) {
			require.Equal(t, "/dev/kvm", path)
			require.Equal(t, os.O_RDWR, flags)
			f, err := os.OpenFile(os.DevNull, flags, mode)
			kvm = f
			return f, err
		},
		ioctl: func(fd int, request uint) (int, error) {
			require.Equal(t, int(kvm.Fd()), fd)
			require.Equal(t, uint(0xae00), request)
			return 12, nil
		},
		output: func(cmd *exec.Cmd) ([]byte, error) {
			commands = append(commands, cmd.Path)
			require.Equal(t, []string{cmd.Path, "--version"}, cmd.Args)
			return []byte("binary v" + Version + "\n"), nil
		},
	}
	version, err := h.check(t.Context())
	require.NoError(t, err)
	require.Equal(t, Version, version)
	require.Equal(t, []string{"/dev/net/tun", "/sys/fs/cgroup/cgroup.controllers", "/usr/bin/slirp4netns", "/usr/bin/unshare", "/usr/bin/nsenter", "/usr/sbin/nft"}, paths)
	require.Equal(t, []string{"mke2fs", "setfacl"}, tools)
	require.Equal(t, []string{Dir + "/firecracker", Dir + "/jailer"}, commands)
	require.Equal(t, ^uintptr(0), kvm.Fd())

	for _, tc := range []struct {
		name, want string
		fail       func(*host)
	}{
		{"unsupported", "requires Linux", func(h *host) { h.platform = "linux/386" }},
		{"root", "unprivileged", func(h *host) { h.uid = 0 }},
		{"missing kit", "installation", func(h *host) {
			h.kit = func(string, *unix.Stat_t) error { return unix.ENOENT }
		}},
		{"old ABI", "got 2", func(h *host) {
			h.landlock = func() (uintptr, error) { return checkABI(2, 0) }
		}},
		{"missing device", "prerequisite", func(h *host) {
			h.stat = func(string) (os.FileInfo, error) { return nil, unix.ENOENT }
		}},
		{"missing tool", exec.ErrNotFound.Error(), func(h *host) {
			h.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
		}},
		{"KVM permissions", "operator KVM access", func(h *host) {
			h.openFile = func(string, int, os.FileMode) (*os.File, error) { return nil, unix.EACCES }
		}},
		{"old KVM", "version 11", func(h *host) {
			h.ioctl = func(int, uint) (int, error) { return 11, nil }
		}},
		{"ioctl failed", "unexpected KVM", func(h *host) {
			h.ioctl = func(int, uint) (int, error) { return 12, unix.EIO }
		}},
		{"execution", "check firecracker", func(h *host) {
			h.output = func(*exec.Cmd) ([]byte, error) { return nil, context.DeadlineExceeded }
		}},
		{"malformed", "firecracker must be version", func(h *host) {
			h.output = func(*exec.Cmd) ([]byte, error) { return []byte("firecracker"), nil }
		}},
		{"mismatch", "jailer must be version", func(h *host) {
			h.output = func(cmd *exec.Cmd) ([]byte, error) {
				if cmd.Path == Dir+"/jailer" {
					return []byte("jailer v1.0.0"), nil
				}
				return []byte("firecracker " + Version), nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := h
			tc.fail(&broken)
			version, err := broken.check(t.Context())
			require.Empty(t, version)
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, ^uintptr(0), kvm.Fd())
		})
	}
}
