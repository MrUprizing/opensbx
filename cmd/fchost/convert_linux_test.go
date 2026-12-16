package main

import (
	"io"
	"os"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/probe"
)

func TestConverterInvocation(t *testing.T) {
	config := t.TempDir() + "/config.json"
	args := []string{"host", "convert", config}
	var l launcher
	run := func() error { return l.run(args, -1, io.Discard) }
	require.ErrorContains(t, run(), "unprivileged operator")
	l.euid = 1000
	require.ErrorContains(t, run(), "unprivileged operator")
	l.uid = l.euid
	l.checkKit = func() error { return unix.EPERM }
	require.ErrorIs(t, run(), unix.EPERM)
	l.checkKit = func() error { return nil }
	require.ErrorIs(t, run(), os.ErrNotExist)
	for _, invalid := range []string{`{`, `{"drives":[{},{}]}`, `{"drives":[{},{},{},{}]}`} {
		require.NoError(t, os.WriteFile(config, []byte(invalid), 0600))
		require.ErrorContains(t, run(), "invalid Firecracker conversion configuration")
	}
	require.NoError(t, os.WriteFile(config, []byte(`{"drives":[
		{"path_on_host":"/source","is_read_only":true},
		{"path_on_host":"/output"},
		{"path_on_host":"/metadata","is_read_only":true}
	]}`), 0600))
	// The converter locks its OS thread until exec. Each subtest owns its thread.
	t.Run("confinement failure prevents exec", func(t *testing.T) {
		l.confine = func(map[string]uint64) error { return unix.EACCES }
		err := run()
		require.ErrorIs(t, err, unix.EACCES)
		require.ErrorContains(t, err, "confine Firecracker converter")
	})
	t.Run("only declared files and no inherited environment", func(t *testing.T) {
		const read = unix.LANDLOCK_ACCESS_FS_READ_FILE
		const write = unix.LANDLOCK_ACCESS_FS_WRITE_FILE
		const vmm = probe.Dir + "/firecracker"
		var tid int
		l.confine = func(files map[string]uint64) error {
			tid = unix.Gettid()
			require.Equal(t, map[string]uint64{
				vmm: read | unix.LANDLOCK_ACCESS_FS_EXECUTE, config: read,
				probe.Dir + "/kernel": read, probe.Dir + "/rootfs-initramfs": read, "/dev/kvm": read | write,
				"/source": read, "/output": read | write, "/metadata": read,
			}, files)
			return nil
		}
		l.exec = func(path string, argv, env []string) error {
			require.Equal(t, tid, unix.Gettid())
			require.Equal(t, vmm, path)
			require.Equal(t, []string{vmm, "--no-api", "--config-file", config}, argv)
			require.Empty(t, env)
			return unix.ENOEXEC
		}
		require.ErrorIs(t, run(), unix.ENOEXEC)
	})
}

func TestConverterKernelFailuresCloseDescriptors(t *testing.T) {
	dir := t.TempDir()
	input := dir + "/input"
	require.NoError(t, os.WriteFile(input, []byte("data"), 0600))
	require.NoError(t, os.Symlink(input, dir+"/link"))
	for _, stage := range []string{"abi", "create", "missing", "directory", "symlink", "add", "privileges", "restrict", "seccomp", "success"} {
		t.Run(stage, func(t *testing.T) {
			var steps []string
			rules, parent := -1, -1
			var st unix.Stat_t
			k := converterKernel{
				abi: func() (uintptr, error) {
					steps = append(steps, "abi")
					if stage == "abi" {
						return 0, unix.ENOSYS
					}
					return 3, nil
				},
				create: func(attr *unix.LandlockRulesetAttr) (uintptr, unix.Errno) {
					steps = append(steps, "create")
					require.Equal(t, uint64(1<<15-1), attr.Handled_access_fs)
					if stage == "create" {
						return 0, unix.EMFILE
					}
					var pipe [2]int
					require.NoError(t, unix.Pipe2(pipe[:], unix.O_CLOEXEC))
					require.NoError(t, unix.Close(pipe[1]))
					rules = pipe[0]
					return uintptr(rules), 0
				},
				add: func(fd uintptr, rule *unix.LandlockPathBeneathAttr) unix.Errno {
					steps = append(steps, "add")
					require.Equal(t, uintptr(rules), fd)
					require.Equal(t, uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE), rule.Allowed_access)
					parent = int(rule.Parent_fd)
					require.NoError(t, unix.Fstat(parent, &st))
					require.Equal(t, uint32(unix.S_IFREG), st.Mode&unix.S_IFMT)
					if stage == "add" {
						return unix.EINVAL
					}
					return 0
				},
				noNewPrivs: func() error {
					steps = append(steps, "privileges")
					require.ErrorIs(t, unix.Fstat(parent, &st), unix.EBADF)
					if stage == "privileges" {
						return unix.EACCES
					}
					return nil
				},
				restrict: func(fd uintptr) unix.Errno {
					steps = append(steps, "restrict")
					require.Equal(t, uintptr(rules), fd)
					require.NoError(t, unix.Fstat(rules, &st))
					if stage == "restrict" {
						return unix.EPERM
					}
					return 0
				},
				seccomp: func(*unix.SockFprog) unix.Errno {
					steps = append(steps, "seccomp")
					if stage == "seccomp" {
						return unix.ENOMEM
					}
					return 0
				},
			}
			path := input
			switch stage {
			case "directory":
				path = dir
			case "symlink":
				path = dir + "/link"
			case "missing":
				path = dir + "/missing"
			}
			err := k.confine(map[string]uint64{path: unix.LANDLOCK_ACCESS_FS_READ_FILE})
			switch stage {
			case "directory", "symlink":
				require.ErrorContains(t, err, "invalid converter input")
				require.Equal(t, []string{"abi", "create"}, steps)
			case "missing":
				require.ErrorIs(t, err, os.ErrNotExist)
				require.Equal(t, []string{"abi", "create"}, steps)
			case "success":
				require.NoError(t, err)
				require.Equal(t, []string{"abi", "create", "add", "privileges", "restrict", "seccomp"}, steps)
			default:
				require.ErrorIs(t, err, map[string]error{"abi": unix.ENOSYS, "create": unix.EMFILE, "add": unix.EINVAL, "privileges": unix.EACCES, "restrict": unix.EPERM, "seccomp": unix.ENOMEM}[stage])
				require.Equal(t, stage, steps[len(steps)-1])
			}
			if rules >= 0 {
				require.ErrorIs(t, unix.Fstat(rules, &st), unix.EBADF)
			}
			if parent >= 0 {
				require.ErrorIs(t, unix.Fstat(parent, &st), unix.EBADF)
			}
		})
	}
}

func TestConverterFilterRejectsForeignArchitectures(t *testing.T) {
	require.ErrorContains(t, (converterKernel{}).denyConverterSockets("unsupported"), "unsupported converter architecture")
	for arch, audit := range map[string]uint32{"amd64": unix.AUDIT_ARCH_X86_64, "arm64": unix.AUDIT_ARCH_AARCH64} {
		k := converterKernel{seccomp: func(prog *unix.SockFprog) unix.Errno {
			filter := unsafe.Slice(prog.Filter, prog.Len)
			require.Equal(t, audit, filter[1].K)
			require.Equal(t, uint8(1), filter[1].Jt)
			require.Equal(t, uint32(unix.SECCOMP_RET_ERRNO|unix.EPERM), filter[2].K)
			return 0
		}}
		require.NoError(t, k.denyConverterSockets(arch))
	}
}
