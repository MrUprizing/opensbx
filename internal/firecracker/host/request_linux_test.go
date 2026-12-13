package host

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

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
