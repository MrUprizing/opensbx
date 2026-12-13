//go:build linux

package guest

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

type command struct {
	id             *identity
	stdout, stderr logBuffer
	done           chan struct{}
	result         *gp.Result // published by closing done after draining both streams
}

func (c *command) status() *gp.Result {
	select {
	case <-c.done:
		return c.result
	default:
		return nil
	}
}

func waitResult(cmd *exec.Cmd) *gp.Result {
	_ = cmd.Wait()
	code := cmd.ProcessState.ExitCode()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		code = 128 + int(status.Signal())
	}
	return &gp.Result{Code: code, FinishedAt: time.Now().UnixMilli()}
}

func (a *agent) register(req gp.Frame) (*command, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(req.ID) != 44 || a.commands[req.ID] != nil || a.closing {
		return nil, sandbox.ErrInvalidInput
	}
	if len(a.commands) >= gp.MaxCommands {
		var oldest string
		var at int64
		for id, c := range a.commands {
			if result := c.status(); result != nil && (oldest == "" || result.FinishedAt < at) {
				oldest, at = id, result.FinishedAt
			}
		}
		if oldest == "" {
			return nil, errors.New("too many active guest commands")
		}
		delete(a.commands, oldest)
	}
	c := &command{done: make(chan struct{})}
	cmd := helperCommand()
	cmd.Stdout, cmd.Stderr = &c.stdout, &c.stderr
	id, err := a.start(cmd, req)
	if err != nil {
		return nil, err
	}
	c.id = id
	a.commands[req.ID] = c
	go func() {
		c.result = waitResult(cmd)
		c.id.close()
		close(c.done)
	}()
	return c, nil
}

func (a *agent) exec(f *os.File, req gp.Frame) error {
	c, err := a.register(req)
	if err != nil {
		return err
	}
	if err := gp.Write(f, gp.Frame{Kind: "started"}); err != nil {
		return err
	}
	return c.wait(f)
}

func (a *agent) query(f *os.File, req gp.Frame) error {
	a.mu.Lock()
	if req.Kind == "results" {
		results := make(map[string]gp.Result)
		for id, c := range a.commands {
			if r := c.status(); r != nil {
				results[id] = *r
			}
		}
		a.mu.Unlock()
		return gp.Write(f, gp.Frame{Kind: "results", Results: results})
	}
	c := a.commands[req.ID]
	a.mu.Unlock()
	if c == nil {
		return sandbox.ErrCommandNotFound
	}
	switch req.Kind {
	case "kill":
		if err := c.id.signal(req.Signal); err != nil {
			return err
		}
		return gp.Write(f, gp.Frame{Kind: "ok"})
	case "status":
		return gp.Write(f, gp.Frame{Kind: "status", Result: c.status()})
	case "wait":
		return c.wait(f)
	case "logs":
		if err := gp.Write(f, gp.Frame{Kind: "tail", Result: c.status(), Data: c.stdout.tail()}); err != nil {
			return err
		}
		return gp.Write(f, gp.Frame{Kind: "tail", Data: c.stderr.tail()})
	case "stdout":
		return c.stream(f, "stdout", &c.stdout)
	case "stderr":
		return c.stream(f, "stderr", &c.stderr)
	}
	return sandbox.ErrInvalidInput
}

func (c *command) wait(f *os.File) error {
	_ = f.SetDeadline(time.Time{})
	select {
	case <-disconnected(f):
		return nil
	case <-c.done:
		_ = f.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return gp.Write(f, gp.Frame{Kind: "exit", Result: c.result})
	}
}

func (c *command) stream(f *os.File, kind string, b *logBuffer) error {
	if err := gp.Write(f, gp.Frame{Kind: "stream"}); err != nil {
		return err
	}
	_ = f.SetReadDeadline(time.Time{})
	gone := disconnected(f)
	var offset uint64
	for {
		// Check completion before taking the buffer snapshot to avoid losing
		// the last chunk when the writer and the reader finish together.
		finished := c.status() != nil
		data, changed, err := b.read(offset)
		_ = f.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err != nil {
			return err
		}
		if len(data) > 0 {
			if err := gp.Write(f, gp.Frame{Kind: kind, Data: data}); err != nil {
				return err
			}
			offset += uint64(len(data))
			continue
		}
		if finished {
			return gp.Write(f, gp.Frame{Kind: "end"})
		}
		select {
		case <-gone:
			return nil
		case <-changed:
		case <-c.done:
		}
	}
}
