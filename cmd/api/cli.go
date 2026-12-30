package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"opensbx/internal/applecontainer"
	"opensbx/internal/cli"
	"opensbx/internal/config"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/processctl"
	"opensbx/internal/runtimechoice"

	"github.com/mattn/go-isatty"
)

const startTimeout = 35 * time.Second

func runCLI(args []string, out io.Writer) error {
	ctx, cancel := signal.NotifyContext(context.Background(), serverSignals()...)
	defer cancel()
	return runCLIContext(ctx, args, out)
}

func runCLIContext(ctx context.Context, args []string, out io.Writer) error {
	err := cli.Execute(ctx, args, os.Stdin, out, os.Stderr, cli.ServerHooks{
		Foreground: func(cfg *config.Config, _ io.Writer) error { return runServer(cfg) },
		Start:      func(cfg *config.Config, out io.Writer) error { return startServer(ctx, cfg, out) },
		Stop:       stopServer,
	})
	if ctx.Err() != nil && err != nil {
		var exit *cli.ExitError
		if !errors.As(err, &exit) {
			return &cli.ExitError{Code: 130}
		}
	}
	return err
}

func startServer(parent context.Context, cfg *config.Config, out io.Writer) error {
	if err := parent.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, startTimeout)
	defer cancel()
	choice, err := runtimechoice.Select(ctx, cfg.Runtime, runtime.GOOS, isatty.IsTerminal(os.Stdin.Fd()), os.Stdin, out)
	if err != nil {
		return fmt.Errorf("could not select a runtime: %w", err)
	}
	switch choice {
	case "container":
		if _, err := applecontainer.Resolve(ctx); err != nil {
			return fmt.Errorf("runtime: Apple Container is not ready: %w", err)
		}
	case "firecracker":
		if _, err := probe.Check(ctx); err != nil {
			return fmt.Errorf("runtime: Firecracker is not ready: %w", err)
		}
	}
	if pid, running, err := processctl.Running(cfg.DataDir); err != nil {
		return err
	} else if running {
		if pid > 0 {
			return fmt.Errorf("OpenSBX is already running (PID %d); use `opensbx stop` first", pid)
		}
		return errors.New("OpenSBX is already starting; wait a moment and retry")
	}
	if err := checkAddressAvailable(cfg.Addr); err != nil {
		return err
	}

	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate OpenSBX executable: %w", err)
	}
	cmd := exec.Command(executable, childArgs(cfg, choice)...)
	return startBackground(parent, cmd, cfg, out, startTimeout)
}

// The child inherits API_KEY through the environment. Never put it in argv.
func childArgs(cfg *config.Config, runtime string) []string {
	args := []string{
		"--runtime", runtime,
		"--addr", cfg.Addr,
		"--data-dir=" + cfg.DataDir,
		"--log-file=" + cfg.LogFile,
		"--minimum-profile", cfg.MinimumProfile,
		"--isolation", cfg.Isolation,
		"--snapshot-budget", fmt.Sprintf("%dMiB", cfg.SnapshotBudgetMiB),
	}
	if cfg.Prewarm {
		args = append(args, "--prewarm")
	}
	return args
}

func startBackground(ctx context.Context, cmd *exec.Cmd, cfg *config.Config, out io.Writer, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := detach(cmd); err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("prepare background process: %w", err)
	}
	defer devNull.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devNull, devNull, devNull
	if err := os.MkdirAll(filepath.Dir(cfg.LogFile), 0o755); err != nil {
		return fmt.Errorf("prepare log directory: %w", err)
	}
	logFile, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log file %q: %w", cfg.LogFile, err)
	}
	logInfo, statErr := logFile.Stat()
	logOffset := int64(0)
	if statErr == nil {
		logOffset = logInfo.Size()
	}
	_ = logFile.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start OpenSBX process: %w", err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- cmd.Wait() }()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		pid, running, err := processctl.Running(cfg.DataDir)
		if ctx.Err() != nil {
			// Only this launch belongs to us. Allow startup cleanup to run
			// before forcing a stuck child to exit.
			if cmd.Process.Signal(os.Interrupt) == nil {
				select {
				case <-childDone:
					return ctx.Err()
				case <-time.After(5 * time.Second):
				}
			}
			_ = cmd.Process.Kill()
			<-childDone
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if running && pid == cmd.Process.Pid {
			addr := cfg.Addr
			if strings.HasSuffix(addr, ":0") {
				addr = readyAddress(cfg.LogFile, logOffset, pid)
			}
			api := ""
			if addr != "" {
				api = " API: http://" + addr
			}
			_, err := fmt.Fprintf(out, "OpenSBX started (PID %d).%s\nLogs: %s\n", pid, api, cfg.LogFile)
			return err
		}
		select {
		case <-ctx.Done():
			continue
		case childErr := <-childDone:
			if running && pid > 0 {
				return fmt.Errorf("OpenSBX is already running (PID %d); use `opensbx stop` first", pid)
			}
			return startupError(cfg.LogFile, logOffset, childErr)
		case <-deadline.C:
			_ = cmd.Process.Kill()
			return fmt.Errorf("OpenSBX did not become ready within %s; check its log at %q", timeout, cfg.LogFile)
		case <-ticker.C:
		}
	}
}

func stopServer(cfg *config.Config, out io.Writer) error {
	pid, err := processctl.Stop(cfg.DataDir, 60*time.Second)
	if errors.Is(err, processctl.ErrNotRunning) {
		return fmt.Errorf("OpenSBX is not running for data directory %q", cfg.DataDir)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "OpenSBX stopped (PID %d).\n", pid)
	return err
}

func checkAddressAvailable(addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return listenError(addr, err)
	}
	return listener.Close()
}

func startupLog(logPath string, offset int64) string {
	file, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() <= offset {
		return ""
	}
	offset = max(offset, info.Size()-64*1024)
	contents := make([]byte, info.Size()-offset)
	if _, err := file.ReadAt(contents, offset); err != nil {
		return ""
	}
	return strings.TrimSpace(string(contents))
}

func readyAddress(logPath string, offset int64, pid int) string {
	marker := fmt.Sprintf("OpenSBX ready (PID %d): ", pid)
	for line := range strings.SplitSeq(startupLog(logPath, offset), "\n") {
		if _, addr, ok := strings.Cut(line, marker); ok {
			if a, err := netip.ParseAddrPort(addr); err == nil && a.Addr().IsLoopback() && a.Port() != 0 {
				return addr
			}
		}
	}
	return ""
}

func startupError(logPath string, offset int64, childErr error) error {
	if text := startupLog(logPath, offset); text != "" {
		line := strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])
		return fmt.Errorf("OpenSBX could not start: %s (log: %s)", line, logPath)
	}
	if childErr != nil {
		return fmt.Errorf("OpenSBX could not start: %w (check log %s)", childErr, logPath)
	}
	return fmt.Errorf("OpenSBX exited before becoming ready; check log %s", logPath)
}
