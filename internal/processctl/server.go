package processctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

var ErrNotRunning = errors.New("OpenSBX is not running")

const (
	lockFileName = "opensbx.lock"
	pidFileName  = "opensbx.pid"
)

type ServerLock struct {
	lock    *flock.Flock
	pidPath string
}

// Acquire holds a per-data-directory lock for the lifetime of a server.
func Acquire(dataDir string) (*ServerLock, error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare server control directory: %w", err)
	}
	path := filepath.Join(dir, lockFileName)
	if file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, fmt.Errorf("open server control lock: %w", err)
	} else {
		_ = file.Close()
	}
	guard := flock.New(path)
	// A concurrent status probe can briefly hold a shared lock while cleaning
	// up a stale PID. Give it time to leave without waiting on a live server.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	acquired, err := guard.TryLockContext(ctx, 5*time.Millisecond)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("lock server control directory: %w", err)
	}
	if !acquired {
		pid, _ := readPID(filepath.Join(dir, pidFileName))
		if pid > 0 {
			return nil, fmt.Errorf("OpenSBX is already running (PID %d)", pid)
		}
		return nil, errors.New("OpenSBX is already starting or running")
	}
	pidPath := filepath.Join(dir, pidFileName)
	_ = os.Remove(pidPath)
	return &ServerLock{lock: guard, pidPath: pidPath}, nil
}

// Publish records the process only after its API listener is ready.
func (l *ServerLock) Publish(pid int) error {
	if l == nil || l.lock == nil || !l.lock.Locked() {
		return errors.New("server control lock is not held")
	}
	if pid <= 0 {
		return errors.New("invalid server PID")
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.pidPath), ".opensbx.pid-*")
	if err != nil {
		return fmt.Errorf("create server process record: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := writePID(tmp, pid); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, l.pidPath); err != nil {
		return fmt.Errorf("publish server process record: %w", err)
	}
	return nil
}

type pidFile interface {
	io.WriteCloser
	Chmod(os.FileMode) error
	Sync() error
}

// Close before publication, preserving the first failure even if Close fails.
func writePID(file pidFile, pid int) error {
	err := file.Chmod(0600)
	if err == nil {
		_, err = fmt.Fprintf(file, "%d\n", pid)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (l *ServerLock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if pid, err := readPID(l.pidPath); err == nil && pid == os.Getpid() {
		_ = os.Remove(l.pidPath)
	}
	err := l.lock.Unlock()
	l.lock = nil
	return err
}

// Running reports whether a server currently holds the control lock. Stale
// process records are removed after acquiring an otherwise-free lock.
func Running(dataDir string) (pid int, running bool, err error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return 0, false, err
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !info.IsDir() {
		return 0, false, fmt.Errorf("server control path %q is not a directory", dir)
	}
	guard := flock.New(filepath.Join(dir, lockFileName))
	// Probes must not mistake another probe for the exclusive server owner.
	acquired, err := guard.TryRLock()
	if err != nil {
		return 0, false, fmt.Errorf("check server process: %w", err)
	}
	if acquired {
		_ = os.Remove(filepath.Join(dir, pidFileName))
		_ = guard.Unlock()
		return 0, false, nil
	}
	pid, _ = readPID(filepath.Join(dir, pidFileName))
	return pid, true, nil
}

// Stop sends the platform's graceful termination signal and waits for release.
func Stop(dataDir string, wait time.Duration) (int, error) {
	return stop(dataDir, wait, signalProcess)
}

func stop(dataDir string, wait time.Duration, signal func(int) error) (int, error) {
	pid, running, err := Running(dataDir)
	if err != nil {
		return 0, err
	}
	if !running {
		return 0, ErrNotRunning
	}
	if pid <= 0 {
		return 0, errors.New("OpenSBX is starting; wait a moment and retry `opensbx stop`")
	}
	if err := signal(pid); err != nil {
		if _, active, checkErr := Running(dataDir); checkErr == nil && !active {
			return pid, nil
		}
		return 0, fmt.Errorf("send shutdown signal to OpenSBX (PID %d): %w", pid, err)
	}
	if wait <= 0 {
		wait = 15 * time.Second
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		current, active, err := Running(dataDir)
		if err != nil {
			return 0, err
		}
		if !active || (current > 0 && current != pid) {
			return pid, nil
		}
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
	}
	return 0, fmt.Errorf("OpenSBX (PID %d) did not stop within %s; check its log and retry", pid, wait)
}

func readPID(path string) (int, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.ParseInt(strings.TrimSpace(string(contents)), 10, 32)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid OpenSBX process record %q", path)
	}
	return int(pid), nil
}
