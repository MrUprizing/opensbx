package fcnet

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReleaseInterruptedSetup(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/net-4-123", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(dir+"/exit", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc/self/ns/net", dir+"/net-4-456"); err != nil {
		t.Fatal(err)
	}
	if err := release(t.Context(), dir); err == nil {
		t.Fatal("accepted an unowned namespace link")
	}
	if err := os.Remove(dir + "/net-4-456"); err != nil {
		t.Fatal(err)
	}
	if err := release(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state was not removed")
	}
}

func TestExitFIFORetainsShutdownHandleUntilReaderExits(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/exit"
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	poll := []unix.PollFd{{Fd: int32(reader), Events: unix.POLLHUP}}
	if n, err := unix.Poll(poll, 0); n != 0 || err != nil {
		t.Fatalf("unexpected initial hangup: %v %v", n, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := release(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost live process handle: %v", err)
	}
	if n, err := unix.Poll(poll, 0); n != 1 || err != nil || poll[0].Revents&unix.POLLHUP == 0 {
		t.Fatalf("missing hangup: %v %v", n, err)
	}
	unix.Close(reader)
	if err := release(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
}
