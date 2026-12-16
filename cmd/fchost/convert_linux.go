package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/probe"
)

// The offline VMM runs as the operator, never as the privileged launcher.
// Restrict the exec thread before Firecracker opens any guest-controlled data.
func (l launcher) convert(config string) error {
	if l.euid == 0 || l.uid != l.euid {
		return errors.New("conversion requires an unprivileged operator")
	}
	if err := l.checkKit(); err != nil {
		return err
	}
	f, err := os.Open(config)
	if err != nil {
		return err
	}
	defer f.Close()
	var vm struct {
		Drives []struct {
			Path     string `json:"path_on_host"`
			ReadOnly bool   `json:"is_read_only"`
		} `json:"drives"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&vm); err != nil || len(vm.Drives) != 3 {
		return errors.New("invalid Firecracker conversion configuration")
	}
	const vmm = probe.Dir + "/firecracker"
	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE
	const write = unix.LANDLOCK_ACCESS_FS_WRITE_FILE
	files := map[string]uint64{
		vmm:                             read | unix.LANDLOCK_ACCESS_FS_EXECUTE,
		probe.Dir + "/kernel":           read,
		probe.Dir + "/rootfs-initramfs": read,
		"/dev/kvm":                      read | write,
		config:                          read,
	}
	for _, d := range vm.Drives {
		files[d.Path] = read
		if !d.ReadOnly {
			files[d.Path] |= write
		}
	}
	runtime.LockOSThread()
	if err := l.confine(files); err != nil {
		return fmt.Errorf("confine Firecracker converter: %w", err)
	}
	return l.exec(vmm, []string{vmm, "--no-api", "--config-file", config}, []string{})
}

// Keep unsafe pointers at the syscall boundary. The policy below owns the
// descriptors and installs each restriction before proceeding to the next.
type converterKernel struct {
	abi        func() (uintptr, error)
	create     func(*unix.LandlockRulesetAttr) (uintptr, unix.Errno)
	add        func(uintptr, *unix.LandlockPathBeneathAttr) unix.Errno
	noNewPrivs func() error
	restrict   func(uintptr) unix.Errno
	seccomp    func(*unix.SockFprog) unix.Errno
}

func confineConverter(files map[string]uint64) error {
	kernel := converterKernel{
		abi: probe.LandlockABI,
		create: func(attr *unix.LandlockRulesetAttr) (uintptr, unix.Errno) {
			fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(attr)), unsafe.Sizeof(*attr), 0)
			return fd, errno
		},
		add: func(rules uintptr, rule *unix.LandlockPathBeneathAttr) unix.Errno {
			_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rules, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(rule)), 0, 0, 0)
			return errno
		},
		noNewPrivs: func() error { return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) },
		restrict: func(rules uintptr) unix.Errno {
			_, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rules, 0, 0)
			return errno
		},
		seccomp: func(prog *unix.SockFprog) unix.Errno {
			_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(prog)))
			return errno
		},
	}
	return kernel.confine(files)
}

func (k converterKernel) confine(files map[string]uint64) error {
	if _, err := k.abi(); err != nil {
		return err
	}
	// All filesystem rights up to and including TRUNCATE (ABI 3).
	// No directory or creation grants.
	attr := unix.LandlockRulesetAttr{Handled_access_fs: (unix.LANDLOCK_ACCESS_FS_TRUNCATE << 1) - 1}
	rules, errno := k.create(&attr)
	if errno != 0 {
		return errno
	}
	defer unix.Close(int(rules))
	for path, access := range files {
		fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err != nil || (st.Mode&unix.S_IFMT != unix.S_IFREG && path != "/dev/kvm") {
			unix.Close(fd)
			return errors.New("invalid converter input")
		}
		rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
		errno = k.add(rules, &rule)
		unix.Close(fd)
		if errno != 0 {
			return errno
		}
	}
	if err := k.noNewPrivs(); err != nil {
		return err
	}
	if errno := k.restrict(rules); errno != 0 {
		return errno
	}
	return k.denyConverterSockets(runtime.GOARCH)
}

// The converter inherits only /dev/null and diagnostic pipes. Deny all
// socket families before exec, including on kernels without Landlock network
// rules. This filter stacks with Firecracker's own per-thread filters.
func (k converterKernel) denyConverterSockets(goarch string) error {
	var arch uint32
	switch goarch {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return errors.New("unsupported converter architecture")
	}
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const eq = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	deny := unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)}
	filter := []unix.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: eq, K: arch, Jt: 1}, deny,
		{Code: load, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 1 << 30, Jf: 1}, deny,
		{Code: eq, K: unix.SYS_SOCKET, Jf: 1}, deny,
		{Code: eq, K: unix.SYS_SOCKETPAIR, Jf: 1}, deny,
		{Code: eq, K: unix.SYS_CONNECT, Jf: 1}, deny,
		{Code: eq, K: unix.SYS_IO_URING_SETUP, Jf: 1}, deny,
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	errno := k.seccomp(&prog)
	runtime.KeepAlive(filter)
	if errno != 0 {
		return errno
	}
	return nil
}
