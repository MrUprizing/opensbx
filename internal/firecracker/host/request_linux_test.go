package host

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/sandbox"
)

func TestVolumeDescriptorsAreBoundedOrderedAndCloseOnExec(t *testing.T) {
	dir := t.TempDir()
	root, err := os.CreateTemp(dir, "root")
	require.NoError(t, err)
	defer root.Close()
	r := Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32), CPUs: 1, Memory: 256}
	for i := range sandbox.MaxMounts {
		f, err := os.CreateTemp(dir, "disk")
		require.NoError(t, err)
		defer f.Close()
		r.Volumes = append(r.Volumes, Volume{CapacityMiB: int64(i + 1), ReadOnly: i%2 == 0, File: f})
	}
	require.NoError(t, r.Validate())
	input, err := requestSocket(r, root)
	require.NoError(t, err)
	defer input.Close()
	got, disk, err := Receive(int(input.Fd()), true)
	require.NoError(t, err)
	defer disk.Close()
	require.Len(t, got.Volumes, sandbox.MaxMounts)
	for i, v := range got.Volumes {
		defer v.File.Close()
		expected, err := r.Volumes[i].File.Stat()
		require.NoError(t, err)
		received, err := v.File.Stat()
		require.NoError(t, err)
		require.True(t, os.SameFile(expected, received))
		require.Equal(t, r.Volumes[i].ReadOnly, v.ReadOnly)
		flags, err := unix.FcntlInt(v.File.Fd(), unix.F_GETFD, 0)
		require.NoError(t, err)
		require.NotZero(t, flags&unix.FD_CLOEXEC)
	}
	r.ReadOnly = true
	require.Error(t, r.Validate())
	r.ReadOnly = false
	r.Volumes = append(r.Volumes, r.Volumes[0])
	require.Error(t, r.Validate())
	_, err = requestSocket(r, root)
	require.Error(t, err)
	r.Volumes = []Volume{{CapacityMiB: MaxVolumeMiB + 1}}
	require.Error(t, r.Validate())
	_, err = requestSocket(r, root)
	require.Error(t, err)
	_, err = requestSocket(r, nil)
	require.Error(t, err)
}

func TestPrepareGrantsVolumeAndSendsItAfterRootDescriptor(t *testing.T) {
	dir := t.TempDir()
	disk, err := os.CreateTemp(dir, "root")
	require.NoError(t, err)
	defer disk.Close()
	require.NoError(t, disk.Truncate(4096))
	require.NoError(t, disk.Chmod(0600))
	volume, err := os.CreateTemp(dir, "volume")
	require.NoError(t, err)
	defer volume.Close()
	require.NoError(t, volume.Truncate(4096))
	require.NoError(t, volume.Chmod(0600))
	toolDir := t.TempDir()
	require.NoError(t, os.WriteFile(toolDir+"/setfacl", []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", toolDir)

	req := Request{
		ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32),
		CPUs: 1, Memory: 128,
		Volumes: []Volume{{CapacityMiB: 1, ReadOnly: true, File: volume}},
	}
	var input *os.File
	_, err = runHelper(t.Context(), "prepare", req, disk, 0, func(cmd *exec.Cmd) ([]byte, error) {
		input = cmd.Stdin.(*os.File)
		got, receivedDisk, err := Receive(int(input.Fd()), true)
		require.NoError(t, err)
		defer receivedDisk.Close()
		require.Len(t, got.Volumes, 1)
		defer got.Volumes[0].File.Close()
		require.Equal(t, req.ID, got.ID)
		originalRoot, err := disk.Stat()
		require.NoError(t, err)
		passedRoot, err := receivedDisk.Stat()
		require.NoError(t, err)
		require.True(t, os.SameFile(originalRoot, passedRoot))
		originalVolume, err := volume.Stat()
		require.NoError(t, err)
		passedVolume, err := got.Volumes[0].File.Stat()
		require.NoError(t, err)
		require.True(t, os.SameFile(originalVolume, passedVolume))
		require.True(t, got.Volumes[0].ReadOnly)
		return []byte(`{}`), nil
	})
	require.NoError(t, err)
	_, err = input.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestVolumeDescriptorValidationFailsBeforeHelperInvocation(t *testing.T) {
	disk, err := os.CreateTemp(t.TempDir(), "root")
	require.NoError(t, err)
	defer disk.Close()
	req := Request{
		ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32),
		CPUs: 1, Memory: 128, Volumes: []Volume{{CapacityMiB: 1}},
	}
	_, err = runHelper(t.Context(), "prepare", req, disk, 0, func(*exec.Cmd) ([]byte, error) {
		t.Fatal("missing volume descriptor reached helper")
		return nil, nil
	})
	require.ErrorContains(t, err, "missing Firecracker volume")
	_, err = requestSocket(req, disk)
	require.ErrorContains(t, err, "missing Firecracker volume")
	req.Volumes[0].File = disk
	_, err = runHelper(t.Context(), "prepare", req, disk, 0, func(*exec.Cmd) ([]byte, error) {
		t.Fatal("empty volume disk reached helper")
		return nil, nil
	})
	require.ErrorContains(t, err, "expected private Firecracker disk")
}

func TestRequestPinsOriginalDiskAndRejectsUnexpectedFDs(t *testing.T) {
	disk, err := os.CreateTemp(t.TempDir(), "disk")
	require.NoError(t, err)
	defer disk.Close()
	want := Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32), CPUs: 1, Memory: 256}
	input, err := requestSocket(want, disk)
	require.NoError(t, err)
	defer input.Close()
	require.NoError(t, os.Rename(disk.Name(), disk.Name()+".old"))
	require.NoError(t, os.WriteFile(disk.Name(), []byte("replacement"), 0600))
	got, received, err := Receive(int(input.Fd()), true)
	require.NoError(t, err)
	defer received.Close()
	require.Equal(t, want, got)
	before, err := disk.Stat()
	require.NoError(t, err)
	after, err := received.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	flags, err := unix.FcntlInt(received.Fd(), unix.F_GETFD, 0)
	require.NoError(t, err)
	require.NotZero(t, flags&unix.FD_CLOEXEC)
	for _, send := range []*os.File{disk, nil} {
		input, err := requestSocket(want, send)
		require.NoError(t, err)
		_, _, err = Receive(int(input.Fd()), send == nil)
		input.Close()
		require.Error(t, err)
	}
}

func TestRejectMalformedHostPackets(t *testing.T) {
	for _, tc := range []struct {
		data string
		fds  []int
	}{
		{`{"Token":"sensitive"`, nil},
		{"{}" + strings.Repeat(" ", maxRequest), nil},
		{"{}", []int{1, 1}},
		{"{}", []int{1, 1, 1}},
		{`{"Volumes":[{"CapacityMiB":1}]}`, []int{1}},
		{`{"Volumes":[{"CapacityMiB":1}]}`, nil},
		{"{}", []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}},
	} {
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		require.NoError(t, err)
		var control []byte
		if tc.fds != nil {
			control = unix.UnixRights(tc.fds...)
		}
		require.NoError(t, unix.Sendmsg(pair[0], []byte(tc.data), control, nil, 0))
		unix.Close(pair[0])
		_, _, err = Receive(pair[1], tc.fds != nil)
		unix.Close(pair[1])
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sensitive")
	}
}

func TestRequestValidationAndIdentityHelpers(t *testing.T) {
	id, token := strings.Repeat("a", 32), strings.Repeat("b", 32)
	require.True(t, ValidID(id))
	for _, invalid := range []string{"", strings.ToUpper(id), id[:31], id[:31] + "g"} {
		require.False(t, ValidID(invalid))
	}
	req := Request{ID: id, Token: token, CPUs: 1, Memory: 128}
	require.NoError(t, req.Validate())
	require.Equal(t, Base+"/firecracker/"+id+"/root", Jail(id))
	require.NotEqual(t, Marker(12, id, token), Marker(13, id, token))
	require.NotEqual(t, Marker(12, id, token), Marker(12, id, id))
	require.Equal(t, 1_000_000_000+0xaaaaaaa, req.UID())

	for _, invalid := range []Request{
		{ID: id, Token: "invalid", CPUs: 1, Memory: 128},
		{ID: id, Token: token, CPUs: 0, Memory: 128},
		{ID: id, Token: token, CPUs: 5, Memory: 128},
		{ID: id, Token: token, CPUs: 1, Memory: 127},
		{ID: id, Token: token, CPUs: 1, Memory: 8193},
		{ID: id, Token: token, CPUs: 1, Memory: 128, Ports: []string{"80"}},
		{ID: id, Token: token, CPUs: 1, Memory: 128, Network: true, Ports: []string{"bad"}},
	} {
		require.Error(t, invalid.Validate())
	}
	tooMany := req
	tooMany.Network = true
	tooMany.Ports = make([]string, 129)
	require.Error(t, tooMany.Validate())
}

func TestReceiveAcceptsPacketWithoutDiskOnlyWhenExpected(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	want := Request{ID: strings.Repeat("c", 32), Token: strings.Repeat("d", 32)}
	data, err := json.Marshal(want)
	require.NoError(t, err)
	require.NoError(t, unix.Sendmsg(pair[0], data, nil, nil, 0))
	got, disk, err := Receive(pair[1], false)
	require.NoError(t, err)
	require.Nil(t, disk)
	require.Equal(t, want, got)
}

func TestRequestSocketRejectsOversizedPacket(t *testing.T) {
	req := Request{Ports: []string{strings.Repeat("x", maxRequest)}}
	_, err := requestSocket(req, nil)
	require.ErrorContains(t, err, "oversize Firecracker host request")
}

func TestGrantDiskRejectsNonPrivateDiskWithoutChangingIt(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "disk")
	require.NoError(t, err)
	defer file.Close()
	req := Request{ID: strings.Repeat("e", 32)}
	err = GrantDisk(context.Background(), req, file)
	require.ErrorContains(t, err, "expected private Firecracker disk")
}

func TestGrantDiskInvokesACLToolAndReportsFailure(t *testing.T) {
	dir := t.TempDir()
	tool := dir + "/setfacl"
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", dir)
	file, err := os.CreateTemp(dir, "disk")
	require.NoError(t, err)
	defer file.Close()
	_, err = file.Write(make([]byte, 4096))
	require.NoError(t, err)
	require.NoError(t, file.Chmod(0600))
	req := Request{ID: strings.Repeat("e", 32)}
	require.NoError(t, GrantDisk(context.Background(), req, file))

	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\necho denied >&2\nexit 7\n"), 0700))
	err = GrantDisk(context.Background(), req, file)
	require.ErrorContains(t, err, "grant VMM disk access")
	require.ErrorContains(t, err, "denied")
}

func TestRunStopsAtHelperValidationBoundary(t *testing.T) {
	_, err := Run(context.Background(), "launch", Request{}, nil)
	require.Error(t, err)
}

func TestRequestTransportErrors(t *testing.T) {
	_, _, err := Receive(-1, false)
	require.ErrorIs(t, err, unix.EBADF)
	for _, oob := range [][]byte{make([]byte, unix.CmsgSpace(4)), unix.UnixCredentials(&unix.Ucred{})} {
		_, disk, err := decodeRequest([]byte("{}"), oob, 0, true)
		require.Error(t, err)
		require.Nil(t, disk)
	}
	file, err := os.CreateTemp(t.TempDir(), "closed")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	_, err = requestSocket(Request{}, file)
	require.ErrorIs(t, err, unix.EBADF)
	require.ErrorIs(t, GrantDisk(t.Context(), Request{}, file), unix.EBADF)
}

func TestHelperProtocol(t *testing.T) {
	dir := t.TempDir()
	disk, err := os.CreateTemp(dir, "disk")
	require.NoError(t, err)
	defer disk.Close()
	require.NoError(t, disk.Truncate(4096))
	require.NoError(t, disk.Chmod(0600))
	// Record the ACL and the object supplied as stdin without touching its permissions.
	require.NoError(t, os.WriteFile(dir+"/setfacl", []byte(`#!/bin/sh
test "$3" -ef "$DISK" || exit 1
echo "$@" >> "${0%/*}/acl"
`), 0700))
	t.Setenv("PATH", dir)
	t.Setenv("DISK", disk.Name())
	req := Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32), CPUs: 2, Memory: 256, ReadOnly: true}
	for _, action := range []string{"check", "remove", "prepare", "launch"} {
		t.Run(action, func(t *testing.T) {
			var input, sent *os.File
			if action == "prepare" || action == "launch" {
				sent = disk
			}
			euid := 123
			if action == "remove" {
				euid = 0
			}
			cfg, err := runHelper(t.Context(), action, req, sent, euid, func(cmd *exec.Cmd) ([]byte, error) {
				want := []string{probe.Helper, action}
				if euid != 0 {
					want = append([]string{"/usr/bin/sudo", "-n", "--"}, want...)
				}
				require.Equal(t, want, cmd.Args)
				require.Equal(t, want[0], cmd.Path)
				if action == "check" {
					require.Nil(t, cmd.Stdin)
				} else {
					input = cmd.Stdin.(*os.File)
					got, received, err := Receive(int(input.Fd()), sent != nil)
					require.NoError(t, err)
					require.Equal(t, req, got)
					if sent != nil {
						defer received.Close()
						info, err := received.Stat()
						require.NoError(t, err)
						original, err := disk.Stat()
						require.NoError(t, err)
						require.True(t, os.SameFile(original, info))
					}
				}
				if action == "launch" {
					acl, err := os.ReadFile(dir + "/acl")
					require.NoError(t, err)
					require.Equal(t, fmt.Sprintf("--set u::rw,u:%d:r,g::-,o::- /proc/self/fd/0\n", req.UID()), string(acl))
				} else {
					require.NoFileExists(t, dir+"/acl")
				}
				return []byte(`{"TAP":"fc0","Ports":{"80/tcp":"9090"}}`), nil
			})
			require.NoError(t, err)
			require.Equal(t, "fc0", cfg.TAP)
			require.Equal(t, "9090", cfg.Ports["80/tcp"])
			if input != nil {
				_, err := input.Stat()
				require.ErrorIs(t, err, os.ErrClosed)
			}
		})
	}
}

func TestHelperFailures(t *testing.T) {
	req := Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32), CPUs: 1, Memory: 256}
	disk, err := os.CreateTemp(t.TempDir(), "small")
	require.NoError(t, err)
	defer disk.Close()
	for _, tc := range []struct {
		action  string
		req     Request
		disk    *os.File
		message string
	}{
		{"prepare", Request{}, disk, "invalid microVM identity"},
		{"launch", req, nil, "missing Firecracker disk"},
		{"launch", req, disk, "expected private Firecracker disk"},
		{"remove", Request{Token: strings.Repeat("x", maxRequest)}, nil, "oversize"},
	} {
		_, err := runHelper(t.Context(), tc.action, tc.req, tc.disk, 0, func(*exec.Cmd) ([]byte, error) {
			t.Fatal("invalid input reached the launcher")
			return nil, nil
		})
		require.ErrorContains(t, err, tc.message)
	}
	var input *os.File
	_, err = runHelper(t.Context(), "remove", req, nil, 0, func(cmd *exec.Cmd) ([]byte, error) {
		input = cmd.Stdin.(*os.File)
		return exec.Command("/bin/sh", "-c", "echo '  failed  ' >&2; exit 7").Output()
	})
	require.EqualError(t, err, "firecracker remove: exit status 7: failed")
	_, err = input.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = runHelper(t.Context(), "check", req, nil, 0, func(*exec.Cmd) ([]byte, error) {
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	_, err = runHelper(t.Context(), "check", req, nil, 0, func(*exec.Cmd) ([]byte, error) {
		return []byte("not JSON"), nil
	})
	require.Error(t, err)
}
