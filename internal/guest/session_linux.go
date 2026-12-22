//go:build linux

package guest

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

type sessionOutput struct {
	mu   *sync.Mutex
	f    *os.File
	kind string
}

func (s sessionOutput) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n := 0; n < len(p); {
		end := min(n+gp.MaxChunk, len(p))
		_ = s.f.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if err := gp.Write(s.f, gp.Frame{Kind: s.kind, Data: p[n:end]}); err != nil {
			_ = s.f.Close()
			return n, err
		}
		n = end
	}
	return len(p), nil
}

func resize(master *os.File, w sandbox.Window) error {
	if master == nil || w.Width == 0 || w.Height == 0 {
		return sandbox.ErrInvalidInput
	}
	raw, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	err = raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: w.Width, Row: w.Height})
	})
	return errors.Join(err, ioctlErr)
}

// pty.Open calls Fd during setup, switching the master to blocking I/O.
// Register a nonblocking descriptor with the Go poller so a deadline can
// interrupt the output drain when a descendant retains the slave.
func openTerminal() (*os.File, *os.File, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, nil, err
	}
	return prepareTerminal(master, slave)
}

// Take ownership of both ends. On failure neither descriptor escapes.
func prepareTerminal(master, slave *os.File) (*os.File, *os.File, error) {
	defer master.Close()
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err == nil {
		if err = unix.SetNonblock(fd, true); err == nil {
			return os.NewFile(uintptr(fd), "pty"), slave, nil
		}
		_ = unix.Close(fd)
	}
	_ = slave.Close()
	return nil, nil, err
}

func sessionInput(f *os.File, input io.WriteCloser, master *os.File, id *identity) {
	// A closed stdin is not a detach. Keep reading control frames so that a
	// later disconnect or window resize still reaches the active session.
	defer id.signal(9)
	terminal := sandbox.TerminalInput{Dst: input}
	var dst io.Writer = input
	if master != nil {
		dst = &terminal
	}
	eof := false
	for {
		frame, err := gp.Read(f)
		if err != nil {
			return
		}
		switch frame.Kind {
		case "stdin":
			if eof {
				return
			}
			if _, err := dst.Write(frame.Data); err != nil && !errors.Is(err, unix.EPIPE) {
				return
			}
		case "resize":
			if err := resize(master, frame.Window); err != nil {
				return
			}
		case "eof":
			if eof {
				return
			}
			eof = true
			if master == nil {
				_ = input.Close()
			} else {
				terminal.EOF()
			}
		default:
			return
		}
	}
}

func (a *agent) session(f *os.File, req gp.Frame) error {
	cmd := helperCommand()
	var mu sync.Mutex
	stdout := sessionOutput{&mu, f, "stdout"}
	var input io.WriteCloser
	var master, slave *os.File
	var err error
	if req.Window.Width != 0 {
		master, slave, err = openTerminal()
		if err != nil {
			return err
		}
		defer master.Close()
		defer slave.Close()
		if err := resize(master, req.Window); err != nil {
			return err
		}
		if err := slave.Chown(a.user.UID, a.user.GID); err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr.Setctty = true
		input = master
	} else {
		cmd.Stdout = stdout
		cmd.Stderr = sessionOutput{&mu, f, "stderr"}
		input, err = cmd.StdinPipe()
		if err != nil {
			return err
		}
		defer input.Close()
	}
	// Serialize the acknowledgement ahead of even the first byte of output.
	mu.Lock()
	id, err := a.start(cmd, req)
	if err != nil {
		mu.Unlock()
		return err
	}
	defer id.close()
	if slave != nil {
		_ = slave.Close()
	}
	err = gp.Write(f, gp.Frame{Kind: "started"})
	mu.Unlock()
	if err != nil {
		_ = id.signal(9)
		_ = cmd.Wait()
		return err
	}
	_ = f.SetReadDeadline(time.Time{})
	go sessionInput(f, input, master, id)
	var drain chan struct{}
	if master != nil {
		drain = make(chan struct{})
		go func() {
			defer close(drain)
			_, _ = io.Copy(stdout, master)
		}()
	}
	result := waitResult(cmd)
	id.close()
	if master != nil {
		// Descendants can keep the slave open after the leader exits.
		_ = master.SetReadDeadline(time.Now().Add(time.Second))
		<-drain
	}
	_ = f.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return gp.Write(f, gp.Frame{Kind: "exit", Result: result})
}
