package sandbox

import (
	"context"
	"io"
)

type Window struct{ Width, Height uint16 }

// TerminalInput emulates EOF on a canonical PTY without closing its output.
// VEOF first releases a pending line; only VEOF on an empty line ends a read.
// Raw-mode programs control their own interpretation of these bytes.
type TerminalInput struct {
	Dst     io.Writer
	pending bool
}

func (in *TerminalInput) Write(p []byte) (int, error) {
	n, err := in.Dst.Write(p)
	if n > 0 {
		switch p[n-1] {
		case '\n', '\r', 4:
			in.pending = false
		default:
			in.pending = true
		}
	}
	return n, err
}

func (in *TerminalInput) EOF() {
	if in.pending {
		_, _ = in.Dst.Write([]byte{4, 4})
	} else {
		_, _ = in.Dst.Write([]byte{4})
	}
}

// Session attaches directly to a foreground process. A nonzero window
// requests a PTY with merged output. Input is closed when the process exits.
type Session struct {
	Ready    func() error // Notify a run's observer once creation is confirmed.
	Input    io.ReadCloser
	Out, Err io.Writer
	Window   Window
	Resize   <-chan Window
}

type SessionRuntime interface {
	Session(context.Context, SandboxID, ProcessRequest, Session) (int, error)
}

type RunService interface {
	SessionRuntime
	Run(context.Context, CreateOptions, ProcessRequest, Session) (int, error)
}
