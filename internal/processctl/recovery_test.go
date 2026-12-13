package processctl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

func TestProbeDoesNotImpersonateServerOrPreventStartup(t *testing.T) {
	dir := t.TempDir()
	probe := flock.New(filepath.Join(dir, lockFileName))
	require.NoError(t, probe.RLock())
	defer probe.Unlock()
	_, active, err := Running(dir)
	require.NoError(t, err)
	require.False(t, active)
	released := time.AfterFunc(20*time.Millisecond, func() { _ = probe.Unlock() })
	defer released.Stop()
	guard, err := Acquire(dir)
	require.NoError(t, err)
	defer guard.Close()
	require.NoError(t, guard.Publish(os.Getpid()))
	pid, active, err := Running(dir)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, os.Getpid(), pid)
}

func TestOnlyOneStartupOwnsDirectory(t *testing.T) {
	dir := t.TempDir()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var guards [2]*ServerLock
	var errs [2]error
	for i := range guards {
		wg.Go(func() {
			<-start
			guards[i], errs[i] = Acquire(dir)
		})
	}
	close(start)
	wg.Wait()
	require.NotEqual(t, errs[0] == nil, errs[1] == nil)
	for i, guard := range guards {
		if guard == nil {
			require.ErrorContains(t, errs[i], "starting or running")
			continue
		}
		defer guard.Close()
		require.NoError(t, guard.Publish(os.Getpid()))
		_, err := Acquire(dir)
		require.ErrorContains(t, err, "already running (PID")
		require.NoError(t, guard.Close())
		require.Error(t, guard.Publish(os.Getpid()))
		require.NoFileExists(t, filepath.Join(dir, pidFileName))
	}
}

func TestStopRequiresPublishedPIDAndHandlesSignalFailures(t *testing.T) {
	dir := t.TempDir()
	guard, err := Acquire(dir)
	require.NoError(t, err)
	defer guard.Close()
	path := filepath.Join(dir, pidFileName)
	for _, contents := range []string{"", "invalid", "-1", "0", "4294967295"} {
		require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
		_, err := stop(dir, time.Second, func(int) error { t.Fatal("invalid PID signaled"); return nil })
		require.ErrorContains(t, err, "starting")
	}
	require.Error(t, guard.Publish(0))
	require.NoError(t, guard.Publish(os.Getpid()))
	_, err = stop(dir, time.Second, func(int) error { return os.ErrPermission })
	require.ErrorIs(t, err, os.ErrPermission)
	_, err = stop(dir, 5*time.Millisecond, func(int) error { return nil })
	require.ErrorContains(t, err, "did not stop")
	pid, err := stop(dir, time.Second, func(int) error {
		require.NoError(t, guard.Close())
		return os.ErrProcessDone
	})
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), pid)
}

func TestControlPathsAndFailedPublication(t *testing.T) {
	require.NotEmpty(t, processTerminationSignals())
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	_, err := Acquire(file)
	require.Error(t, err)
	_, _, err = Running(file)
	require.Error(t, err)
	_, err = Stop(file, 0)
	require.Error(t, err)
	_, err = Stop(filepath.Join(dir, "missing"), 0)
	require.ErrorIs(t, err, ErrNotRunning)
	badLock := filepath.Join(dir, lockFileName)
	require.NoError(t, os.Mkdir(badLock, 0700))
	_, err = Acquire(dir)
	require.Error(t, err)
	require.NoError(t, os.Remove(badLock))
	lock, err := Acquire(dir)
	require.NoError(t, err)
	defer lock.Close()
	record := lock.pidPath
	lock.pidPath = filepath.Join(file, pidFileName)
	require.ErrorContains(t, lock.Publish(os.Getpid()), "create server process record")
	lock.pidPath = record
	require.NoError(t, os.Mkdir(lock.pidPath, 0700))
	require.ErrorContains(t, lock.Publish(os.Getpid()), "publish server process record")
	leftovers, err := filepath.Glob(filepath.Join(dir, ".opensbx.pid-*"))
	require.NoError(t, err)
	require.Empty(t, leftovers)
}

type failingPIDFile struct {
	*os.File
	syncErr error
}

func (f failingPIDFile) Sync() error { return f.syncErr }
func (f failingPIDFile) Close() error {
	_ = f.File.Close()
	return os.ErrClosed
}

func TestPIDRecordFailuresCloseFileAndPreserveFirstError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		syncErr error
		want    error
	}{
		{"sync and close", os.ErrPermission, os.ErrPermission},
		{"close only", nil, os.ErrClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "pid")
			require.NoError(t, err)
			require.ErrorIs(t, writePID(failingPIDFile{f, tc.syncErr}, 123), tc.want)
			// Stat on a closed Windows handle may return ERROR_INVALID_HANDLE.
			require.Equal(t, ^uintptr(0), f.Fd())
		})
	}
}

func TestStopReportsFailedProbeIfControlDirectoryIsReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	guard, err := Acquire(dir)
	require.NoError(t, err)
	defer guard.Close()
	require.NoError(t, guard.Publish(os.Getpid()))
	_, err = stop(dir, 0, func(int) error {
		require.NoError(t, guard.Close())
		require.NoError(t, os.Remove(filepath.Join(dir, lockFileName)))
		require.NoError(t, os.Remove(dir))
		return os.WriteFile(dir, nil, 0600)
	})
	require.ErrorContains(t, err, "not a directory")
}

func TestRunningRejectsInvalidControlPath(t *testing.T) {
	_, active, err := Running(filepath.Join(t.TempDir(), "bad\x00path"))
	require.Error(t, err)
	require.False(t, active)
}

func TestAbruptOwnerExitReleasesLock(t *testing.T) {
	const key = "OPENSBX_TEST_CRASH_DIR"
	if dir := os.Getenv(key); dir != "" {
		owner, err := Acquire(dir)
		require.NoError(t, err)
		require.NoError(t, owner.Publish(os.Getpid()))
		os.Exit(23)
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestAbruptOwnerExitReleasesLock$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "%s", out)
	require.Equal(t, 23, exit.ExitCode(), "%s", out)
	require.FileExists(t, filepath.Join(dir, pidFileName))
	next, err := Acquire(dir)
	require.NoError(t, err)
	defer next.Close()
	require.NoFileExists(t, next.pidPath)
}
