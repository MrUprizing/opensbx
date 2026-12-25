//go:build linux

package firecracker

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

// A separate vsock session carries only relay frames. The launch path holds
// the native lock and has already authenticated the running jail.
func (c *Client) relay(ctx context.Context, id string, p sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	g, err := connectGuest(ctx, c.backend.jail(id)+"/guest.sock")
	if err != nil {
		return 0, err
	}
	defer g.Close()
	if _, err = g.call(gp.Frame{Kind: "session", Process: &p}, "started"); err != nil {
		return 0, err
	}
	_ = g.SetDeadline(time.Time{})
	return attachGuest(ctx, g, s)
}

func (c *Client) Session(ctx context.Context, id string, p sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	if err := gp.ValidateProcess(&p); err != nil {
		return 0, err
	}
	if (s.Window.Width == 0) != (s.Window.Height == 0) {
		return 0, sandbox.ErrInvalidInput
	}
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return 0, err
	}
	g, err := c.dialGuestLocked(ctx, id)
	if err != nil {
		unlock()
		return 0, err
	}
	defer g.Close()
	_, err = g.call(gp.Frame{Kind: "session", Process: &p, Window: s.Window}, "started")
	unlock()
	if err != nil {
		return 0, err
	}
	_ = g.SetDeadline(time.Time{})
	return attachGuest(ctx, g, s)
}

func attachGuest(ctx context.Context, g io.ReadWriteCloser, s sandbox.Session) (int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	var mu sync.Mutex
	defer func() {
		cancel(nil)
		_ = g.Close()
		if s.Input != nil {
			_ = s.Input.Close()
		}
		wg.Wait()
	}()
	send := func(f gp.Frame) bool {
		mu.Lock()
		defer mu.Unlock()
		if err := gp.Write(g, f); err != nil {
			// The guest may close input when a short command exits.
			// Let the receiver drain any pending exit frame.
			return false
		}
		return true
	}
	wg.Go(func() {
		if s.Input != nil {
			buf := make([]byte, gp.MaxChunk)
			for {
				n, err := s.Input.Read(buf)
				if n > 0 && !send(gp.Frame{Kind: "stdin", Data: buf[:n]}) {
					return
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					cancel(err)
					_ = g.Close()
					return
				}
			}
		}
		send(gp.Frame{Kind: "eof"})
	})
	if s.Window.Width != 0 && s.Resize != nil {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case w, ok := <-s.Resize:
					if !ok || !send(gp.Frame{Kind: "resize", Window: w}) {
						return
					}
				}
			}
		})
	}
	for {
		f, err := gp.Read(g)
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		if err != nil {
			return 0, err
		}
		var w io.Writer
		switch f.Kind {
		case "stdout":
			w = s.Out
		case "stderr":
			w = s.Err
		case "exit":
			if f.Result == nil || f.Result.Code < 0 || f.Result.Code > 255 {
				return 0, errors.New("invalid session exit status")
			}
			return f.Result.Code, nil
		default:
			return 0, f.Expect("exit")
		}
		if w != nil {
			if n, err := w.Write(f.Data); err != nil {
				return 0, err
			} else if n != len(f.Data) {
				return 0, io.ErrShortWrite
			}
		}
	}
}
