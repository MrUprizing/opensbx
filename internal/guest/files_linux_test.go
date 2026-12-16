//go:build linux

package guest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestFileRPC(t *testing.T) {
	// The subprocess receives the same fd 3 and stdio as /init launch, but
	// only handles local names in the fixture's private working directory.
	if len(os.Args) == 4 && os.Args[2] == "--" && os.Args[3] == "file" {
		var p payload
		f := os.NewFile(3, "payload")
		require.NoError(t, json.NewDecoder(f).Decode(&p))
		require.NoError(t, f.Close())
		require.Nil(t, p.Request.Process)
		require.True(t, filepath.IsLocal(p.Request.Path))
		if err := fileOperation(p.Request); err != nil {
			fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	a := workloadAgent(t, "/proc/self/exe", "-test.run=^TestFileRPC$", "--", "file")
	req := processFrame("write")
	req.Path = "dir/file"
	req.Data = []byte{0, 1, 2, 0xff}
	client, finish := requestAsync(t, a, req)
	require.Empty(t, readFrame(t, client, "file").Data)
	finish()
	client, finish = requestAsync(t, a, gp.Frame{Kind: "read", Path: req.Path})
	require.Equal(t, req.Data, readFrame(t, client, "file").Data)
	finish()
	listing, err := a.file(gp.Frame{Kind: "list", Path: "dir"}, 10*time.Second)
	require.NoError(t, err)
	require.Contains(t, string(listing), " file\n")
	_, err = a.file(gp.Frame{Kind: "delete", Path: "dir"}, 10*time.Second)
	require.NoError(t, err)
	require.ErrorContains(t, a.handle(nil, gp.Frame{Kind: "read", Path: req.Path}), "no such file")
	require.ErrorIs(t, a.handle(nil, gp.Frame{Kind: "read"}), sandbox.ErrInvalidInput)

	req.Data = bytes.Repeat([]byte{'x'}, gp.MaxFile+1)
	_, err = a.file(req, 10*time.Second)
	require.NoError(t, err)
	_, err = a.file(gp.Frame{Kind: "read", Path: req.Path}, 10*time.Second)
	require.EqualError(t, err, "file exceeds 4 MiB")
}

func TestFileTimeoutStopsOwnedHelper(t *testing.T) {
	a := shellAgent(t, "exec sleep 10")
	_, err := a.file(gp.Frame{Kind: "read", Path: "target"}, time.Millisecond)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, unix.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
}

func TestFileErrorsAndListingBudget(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "entry")
	require.ErrorIs(t, fileOperation(gp.Frame{Kind: "read", Path: name}), os.ErrNotExist)
	require.NoError(t, os.WriteFile(name, nil, 0600))
	require.Error(t, fileOperation(gp.Frame{Kind: "write", Path: filepath.Join(name, "child")}))
	require.ErrorIs(t, listDir(name, io.Discard), unix.ENOTDIR)
	f, err := os.Open(dir)
	require.NoError(t, err)
	require.EqualError(t, writeListing(f, io.Discard, 1), "directory listing exceeds 4 MiB")
	require.NoError(t, f.Close())
	require.ErrorContains(t, writeListing(f, io.Discard, gp.MaxFile), "closed")
	require.ErrorIs(t, listDir(dir, f), os.ErrClosed)
}

func TestWriteAbortsWhenTruncationIsForbidden(t *testing.T) {
	fd, err := unix.MemfdCreate("sealed", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	f := os.NewFile(uintptr(fd), "sealed")
	defer f.Close()
	_, err = f.WriteString("original")
	require.NoError(t, err)
	_, err = unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK)
	require.NoError(t, err)
	path := fmt.Sprintf("/proc/self/fd/%d", fd)
	require.ErrorIs(t, fileOperation(gp.Frame{Kind: "write", Path: path}), unix.EPERM)
	require.Equal(t, "original", mustReadFile(t, path))
}

func mustReadFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	require.NoError(t, err)
	return string(b)
}

func TestFileOperationRejectsUnsafeTargets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Chdir(dir)
	for _, path := range []string{".", ".."} {
		err := fileOperation(gp.Frame{Kind: "delete", Path: path})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	require.ErrorIs(t, fileOperation(gp.Frame{Kind: "unknown", Path: "x"}), sandbox.ErrInvalidInput)
	require.Error(t, fileOperation(gp.Frame{Kind: "read", Path: t.TempDir()}))
}
