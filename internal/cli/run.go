package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"unicode/utf8"

	"golang.org/x/term"
	"opensbx/internal/client"
	"opensbx/models"
)

func runOnce(ctx context.Context, c *client.Client, req models.RunRequest, asJSON bool, out, stderr io.Writer) error {
	stdout := out
	var capture jsonCapture
	if asJSON {
		stdout = captureWriter{&capture, &capture.stdout}
		stderr = captureWriter{&capture, &capture.stderr}
	}
	code, err := c.Run(ctx, req, stdout, stderr)
	if err != nil {
		return err
	}
	if asJSON {
		if !utf8.Valid(capture.stdout.Bytes()) || !utf8.Valid(capture.stderr.Bytes()) {
			return errors.New("run output is not UTF-8; redirect raw output instead")
		}
		if err := output(out, models.RunResult{ExitCode: code, Stdout: capture.stdout.String(), Stderr: capture.stderr.String()}, true); err != nil {
			return err
		}
	}
	return guestExit(models.CommandDetail{ExitCode: &code})
}

func terminal(ctx context.Context, c *client.Client, id string, create *models.CreateSandboxRequest, exec models.ExecCommandRequest, o *options, in io.Reader, out, stderr io.Writer) error {
	req := models.TerminalRequest{Exec: exec, Sandbox: create, Interactive: o.interactive}
	req.Type = "start"
	var size func() (uint16, uint16)
	if o.tty {
		req.Width, req.Height = 80, 24
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fd := int(f.Fd())
			size = func() (uint16, uint16) {
				w, h, err := term.GetSize(fd)
				if err != nil || w <= 0 || h <= 0 {
					return 0, 0
				}
				return uint16(w), uint16(h)
			}
			if w, h := size(); w > 0 && h > 0 {
				req.Width, req.Height = w, h
			}
			if o.interactive {
				state, err := term.MakeRaw(fd)
				if err != nil {
					return err
				}
				defer term.Restore(fd, state)
			}
		}
	}
	// epoll cannot poll regular files or /dev/null. On Windows the console
	// reader opens CONIN$ regardless of any redirection of stdin.
	if f, ok := in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && !term.IsTerminal(int(f.Fd())) {
			if info.Mode().IsRegular() || info.Mode()&os.ModeCharDevice != 0 {
				in = struct{ io.Reader }{f}
			} else if runtime.GOOS == "windows" {
				in = struct{ io.ReadCloser }{f}
			}
		}
	}
	code, err := c.Terminal(ctx, id, req, in, out, stderr, size)
	if err != nil {
		return err
	}
	return guestExit(models.CommandDetail{ExitCode: &code})
}
