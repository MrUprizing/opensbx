//go:build linux

// Package host defines the narrow interface to the privileged Linux launcher.
package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/fcnet"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/sandbox"
)

const Base = "/srv/opensbx"

type Request struct {
	ID, Token         string
	CPUs              int
	Memory            int64
	ReadOnly, Network bool
	Ports             []string
}

func ValidID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil && strings.ToLower(id) == id
}

func (r Request) Validate() error {
	if !ValidID(r.ID) || !ValidID(r.Token) {
		return errors.New("invalid microVM identity")
	}
	if r.CPUs < 1 || r.CPUs > 4 || r.Memory < 128 || r.Memory > 8192 {
		return errors.New("invalid microVM size")
	}
	if len(r.Ports) > 128 || !r.Network && len(r.Ports) > 0 {
		return errors.New("invalid microVM port configuration")
	}
	_, err := sandbox.ParsePorts(r.Ports)
	return err
}

func Jail(id string) string { return filepath.Join(Base, "firecracker", id, "root") }

// Marker lets the unprivileged daemon authenticate a live jail before using
// either socket without exposing the cleanup token in the readable marker.
func Marker(owner int, id, token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", owner, id, token))))
}

// The operator reserves this high UID range for the VMMs. The launcher also
// reserves each UID exclusively for the lifetime of its jail.
func (r Request) UID() int {
	n, _ := strconv.ParseUint(r.ID[:7], 16, 32)
	return 1_000_000_000 + int(n)
}

// Send one bounded packet through stdin. sudo closes extra descriptors, so
// pass the disk with the request rather than putting secrets in argv or env.
const maxRequest = 16 << 10

func requestSocket(request Request, disk *os.File) (*os.File, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if len(data) > maxRequest {
		return nil, errors.New("oversize Firecracker host request")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pair[0])
	var rights []byte
	if disk != nil {
		rights = unix.UnixRights(int(disk.Fd()))
	}
	err = unix.Sendmsg(pair[0], data, rights, nil, unix.MSG_NOSIGNAL)
	runtime.KeepAlive(disk)
	if err != nil {
		unix.Close(pair[1])
		return nil, err
	}
	return os.NewFile(uintptr(pair[1]), "host-request"), nil
}

// Receive rejects incomplete packets and unexpected descriptors before the
// privileged helper mutates anything. The caller owns the returned file.
func Receive(fd int, wantDisk bool) (Request, *os.File, error) {
	var req Request
	data, oob := make([]byte, maxRequest), make([]byte, unix.CmsgSpace(4))
	n, oobn, flags, _, err := unix.Recvmsg(fd, data, oob, unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
	if err != nil {
		return req, nil, err
	}
	return decodeRequest(data[:n], oob[:oobn], flags, wantDisk)
}

func decodeRequest(data, oob []byte, flags int, wantDisk bool) (Request, *os.File, error) {
	var req Request
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return req, nil, err
	}
	var disk *os.File
	if len(msgs) == 1 {
		fds, err := unix.ParseUnixRights(&msgs[0])
		if err != nil {
			return req, nil, err
		}
		if len(fds) != 1 {
			for _, f := range fds {
				unix.Close(f)
			}
			return req, nil, errors.New("expected one Firecracker disk")
		}
		disk = os.NewFile(uintptr(fds[0]), "disk")
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || len(msgs) > 1 || (disk != nil) != wantDisk || json.Unmarshal(data, &req) != nil {
		if disk != nil {
			disk.Close()
		}
		return Request{}, nil, errors.New("invalid Firecracker host request")
	}
	return req, disk, nil
}

func Run(ctx context.Context, action string, request Request, disk *os.File) (fcnet.Config, error) {
	if err := probe.CheckHelper(); err != nil {
		return fcnet.Config{}, err
	}
	return runHelper(ctx, action, request, disk, os.Geteuid(), (*exec.Cmd).Output)
}

func runHelper(ctx context.Context, action string, request Request, disk *os.File, euid int, output func(*exec.Cmd) ([]byte, error)) (fcnet.Config, error) {
	var network fcnet.Config
	args := []string{probe.Helper, action}
	if euid != 0 {
		args = append([]string{"/usr/bin/sudo", "-n", "--"}, args...)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if action == "launch" || action == "prepare" {
		if err := request.Validate(); err != nil {
			return network, err
		}
		if disk == nil {
			return network, errors.New("missing Firecracker disk")
		}
		if action == "launch" {
			if err := GrantDisk(ctx, request, disk); err != nil {
				return network, err
			}
		}
	}
	if action != "check" {
		input, err := requestSocket(request, disk)
		if err != nil {
			return network, err
		}
		defer input.Close()
		cmd.Stdin = input
	}
	out, err := output(cmd)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return network, fmt.Errorf("firecracker %s: %w: %s", action, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return network, err
	}
	err = json.Unmarshal(out, &network)
	return network, err
}

// GrantDisk is deferred until after verification for newly created disks.
// A staged clone stays private to the operator even when pinned in the jail.
func GrantDisk(ctx context.Context, request Request, file *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Nlink != 1 || st.Size < 4096 || st.Mode&07777 != 0600 {
		return errors.New("expected private Firecracker disk")
	}
	perms := "rw"
	if request.ReadOnly {
		perms = "r"
	}
	acl := exec.CommandContext(ctx, "setfacl", "--set", fmt.Sprintf("u::rw,u:%d:%s,g::-,o::-", request.UID(), perms), "/proc/self/fd/0")
	acl.Stdin = file
	if out, err := acl.CombinedOutput(); err != nil {
		return fmt.Errorf("grant VMM disk access: %w: %s", err, out)
	}
	return nil
}
