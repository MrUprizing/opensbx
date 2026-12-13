//go:build linux

package guest

import (
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"opensbx/internal/sandbox"
)

func restrict(user credentials, p sandbox.SecurityPolicy) error {
	// Never permit mount, raw device creation, ptrace, module loading,
	// networking administration or access to the initramfs from a workload.
	var allowed uint32
	if !p.DropAllCapabilities && user.UID == 0 {
		for _, cap := range []uint{unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER, unix.CAP_FSETID, unix.CAP_KILL, unix.CAP_SETGID, unix.CAP_SETUID, unix.CAP_NET_BIND_SERVICE, unix.CAP_SETFCAP} {
			allowed |= 1 << cap
		}
	}
	for cap := uintptr(0); ; cap++ {
		_, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, cap, 0, 0, 0)
		if errors.Is(err, unix.EINVAL) {
			break
		}
		if err != nil {
			return err
		}
		if allowed&(1<<cap) == 0 {
			if err := unix.Prctl(unix.PR_CAPBSET_DROP, cap, 0, 0, 0); err != nil {
				return err
			}
		}
	}
	if err := unix.Setgroups(nil); err != nil {
		return err
	}
	if err := unix.Setgid(user.GID); err != nil {
		return err
	}
	if err := unix.Setuid(user.UID); err != nil {
		return err
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{{Effective: allowed, Permitted: allowed}, {}}
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		return err
	}
	// Also required for installing the unprivileged filter in compatible mode.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	return blockVsock()
}

// Keep the control transport host-only, including from root workloads.
// Reject foreign ABIs and io_uring socket creation as well as direct vsock.
func blockVsock() error {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return sandbox.ErrUnsupported
	}
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const eq = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	const deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	rules := []unix.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: eq, K: arch, Jt: 1},
		{Code: ret, K: deny},
		{Code: load, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 1 << 30, Jt: 4},
		{Code: eq, K: unix.SYS_IO_URING_SETUP, Jt: 3},
		{Code: eq, K: unix.SYS_SOCKET, Jf: 3},
		{Code: load, K: 16}, // seccomp_data.args[0]
		{Code: eq, K: unix.AF_VSOCK, Jf: 1},
		{Code: ret, K: deny},
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(rules)), Filter: &rules[0]}
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(rules)
	if errno != 0 {
		return errno
	}
	return nil
}

// Exercise the installed filter on the actual workload thread, after the same
// credential changes used for exec. Never connect to a peer or create a ring.
func verifyWorkloadFilter() error {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err == nil {
		unix.Close(fd)
	}
	if !errors.Is(err, unix.EPERM) {
		return errors.New("workload vsock filter not enforced")
	}
	// Invalid arguments would fail with EINVAL/EFAULT without the filter.
	if _, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 0, 0, 0); errno != unix.EPERM {
		return errors.New("workload io_uring filter not enforced")
	}
	return nil
}
