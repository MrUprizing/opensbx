//go:build linux

package guest

import (
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/sandbox"
)

func TestRestrictDropsBoundingSetBeforeChangingIdentity(t *testing.T) {
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skip("workload filters require arm64 or amd64")
	}
	for _, tc := range []struct {
		name    string
		uid     int
		dropAll bool
		retain  []uintptr
	}{
		{"root", 0, false, []uintptr{unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER, unix.CAP_FSETID,
			unix.CAP_KILL, unix.CAP_SETGID, unix.CAP_SETUID, unix.CAP_NET_BIND_SERVICE, unix.CAP_SETFCAP}},
		{"restricted root", 0, true, nil},
		{"unprivileged", 501, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []string
			var dropped []uintptr
			var caps []unix.CapUserData
			s := securityOps{
				prctlRetInt: func(op int, cap, _, _, _ uintptr) (int, error) {
					require.Equal(t, unix.PR_CAPBSET_READ, op)
					if cap > 40 {
						steps = append(steps, "bounded")
						return 0, unix.EINVAL
					}
					return 1, nil
				},
				prctl: func(op int, arg, _, _, _ uintptr) error {
					if op == unix.PR_CAPBSET_DROP {
						require.Empty(t, steps)
						dropped = append(dropped, arg)
						return nil
					}
					require.Equal(t, unix.PR_SET_NO_NEW_PRIVS, op)
					require.Equal(t, uintptr(1), arg)
					steps = append(steps, "no new privileges")
					return nil
				},
				setgroups: func(groups []int) error {
					require.Empty(t, groups)
					steps = append(steps, "clear groups")
					return nil
				},
				setgid: func(gid int) error {
					require.Equal(t, 77, gid)
					steps = append(steps, "gid")
					return nil
				},
				setuid: func(uid int) error {
					require.Equal(t, tc.uid, uid)
					steps = append(steps, "uid")
					return nil
				},
				capset: func(h *unix.CapUserHeader, data *unix.CapUserData) error {
					require.Equal(t, unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, *h)
					caps = slices.Clone(unsafe.Slice(data, 2))
					steps = append(steps, "capset")
					return nil
				},
				install: func(*unix.SockFprog) unix.Errno {
					steps = append(steps, "filter")
					return 0
				},
			}
			err := s.restrict(credentials{UID: tc.uid, GID: 77}, sandbox.SecurityPolicy{DropAllCapabilities: tc.dropAll})
			require.NoError(t, err)
			require.Equal(t, []string{"bounded", "clear groups", "gid", "uid", "capset", "no new privileges", "filter"}, steps)
			var mask uint32
			for i := uintptr(0); i <= 40; i++ {
				if slices.Contains(tc.retain, i) {
					mask |= 1 << i
					require.NotContains(t, dropped, i)
				} else {
					require.Contains(t, dropped, i)
				}
			}
			require.Equal(t, []unix.CapUserData{{Effective: mask, Permitted: mask}, {}}, caps)
		})
	}
}

func TestRestrictStopsAtFirstKernelError(t *testing.T) {
	order := []string{"read", "drop", "groups", "gid", "uid", "capset", "no new privileges", "filter"}
	for i, fail := range order {
		t.Run(fail, func(t *testing.T) {
			var steps []string
			step := func(name string) error {
				steps = append(steps, name)
				if name == fail {
					return unix.EACCES
				}
				return nil
			}
			s := securityOps{
				prctlRetInt: func(_ int, cap, _, _, _ uintptr) (int, error) {
					if cap != 0 {
						return 0, unix.EINVAL
					}
					return 1, step("read")
				},
				prctl: func(op int, _, _, _, _ uintptr) error {
					if op == unix.PR_CAPBSET_DROP {
						return step("drop")
					}
					return step("no new privileges")
				},
				setgroups: func([]int) error { return step("groups") },
				setgid:    func(int) error { return step("gid") },
				setuid:    func(int) error { return step("uid") },
				capset:    func(*unix.CapUserHeader, *unix.CapUserData) error { return step("capset") },
				install: func(*unix.SockFprog) unix.Errno {
					steps = append(steps, "filter")
					return unix.EACCES
				},
			}
			err := s.restrict(credentials{UID: 501}, sandbox.SecurityPolicy{})
			if fail == "filter" && runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
				require.ErrorIs(t, err, sandbox.ErrUnsupported)
				return
			}
			require.ErrorIs(t, err, unix.EACCES)
			require.Equal(t, order[:i+1], steps)
		})
	}
}

// Interpret the classic BPF subset used by the workload filter against
// synthetic seccomp_data words, without installing a filter on a test thread.
func filterVerdict(t *testing.T, rules []unix.SockFilter, arch, syscall, arg uint32) uint32 {
	t.Helper()
	words := [16]uint32{0: syscall, 1: arch, 4: arg}
	var acc uint32
	for pc := 0; pc < len(rules); pc++ {
		r := rules[pc]
		switch r.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			require.Zero(t, r.K%4)
			acc = words[r.K/4]
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K:
			if acc == r.K || (r.Code&0xf0 == unix.BPF_JGE && acc > r.K) {
				pc += int(r.Jt)
			} else {
				pc += int(r.Jf)
			}
		case unix.BPF_RET | unix.BPF_K:
			return r.K
		default:
			t.Fatalf("unexpected BPF instruction: %#v", r)
		}
	}
	t.Fatal("filter did not return a verdict")
	return 0
}

func TestWorkloadFilterDeniesControlTransportAndForeignABIs(t *testing.T) {
	var rules []unix.SockFilter
	s := securityOps{install: func(prog *unix.SockFprog) unix.Errno {
		rules = slices.Clone(unsafe.Slice(prog.Filter, prog.Len))
		return 0
	}}
	require.ErrorIs(t, s.blockVsock("unsupported"), sandbox.ErrUnsupported)
	require.Nil(t, rules)
	const deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	for machine, arch := range map[string]uint32{"amd64": unix.AUDIT_ARCH_X86_64, "arm64": unix.AUDIT_ARCH_AARCH64} {
		require.NoError(t, s.blockVsock(machine))
		require.Equal(t, deny, filterVerdict(t, rules, 0, unix.SYS_READ, 0))
		require.Equal(t, deny, filterVerdict(t, rules, arch, 1<<30|unix.SYS_READ, 0))
		require.Equal(t, deny, filterVerdict(t, rules, arch, unix.SYS_IO_URING_SETUP, 0))
		require.Equal(t, deny, filterVerdict(t, rules, arch, unix.SYS_SOCKET, unix.AF_VSOCK))
		require.Equal(t, uint32(unix.SECCOMP_RET_ALLOW), filterVerdict(t, rules, arch, unix.SYS_SOCKET, unix.AF_INET))
		require.Equal(t, uint32(unix.SECCOMP_RET_ALLOW), filterVerdict(t, rules, arch, unix.SYS_READ, unix.AF_VSOCK))
	}
}

func TestVerifyWorkloadFilterRequiresExplicitDenial(t *testing.T) {
	for _, tc := range []struct {
		name      string
		socketErr error
		ringErr   unix.Errno
		want      string
	}{
		{"enforced", unix.EPERM, unix.EPERM, ""},
		{"socket allowed", nil, unix.EPERM, "vsock"},
		{"socket unavailable", unix.EAFNOSUPPORT, unix.EPERM, "vsock"},
		{"ring unfiltered", unix.EPERM, unix.EINVAL, "io_uring"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var closed, attempted bool
			s := securityOps{
				socket: func(domain, typ, protocol int) (int, error) {
					require.Equal(t, []int{unix.AF_VSOCK, unix.SOCK_STREAM | unix.SOCK_CLOEXEC, 0}, []int{domain, typ, protocol})
					return 42, tc.socketErr
				},
				close: func(fd int) error {
					require.Equal(t, 42, fd)
					closed = true
					return nil
				},
				syscall: func(n, a, b, c uintptr) (uintptr, uintptr, unix.Errno) {
					require.Equal(t, []uintptr{unix.SYS_IO_URING_SETUP, 0, 0, 0}, []uintptr{n, a, b, c})
					attempted = true
					return 0, 0, tc.ringErr
				},
			}
			err := s.verifyWorkloadFilter()
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			require.Equal(t, tc.socketErr == nil, closed)
			require.Equal(t, tc.socketErr == unix.EPERM, attempted)
		})
	}
}
