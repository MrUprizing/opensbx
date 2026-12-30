package sandbox

import (
	"context"
	"io"
)

type Window struct{ Width, Height uint16 }

const (
	terminalEOF   = '\x04' // VEOF (Ctrl-D)
	terminalLNext = '\x16' // VLNEXT (Ctrl-V)
)

// TerminalInput emulates EOF on a canonical PTY with default control characters.
// VEOF first releases a pending line; only VEOF on an empty line ends a read.
// Raw mode or custom terminal settings may deliver these bytes as data.
// Use a non-PTY session for binary input.
type TerminalInput struct {
	Dst         io.Writer
	pending     bool
	literalNext bool
}

func (in *TerminalInput) Write(p []byte) (int, error) {
	n, err := in.Dst.Write(p)
	for _, b := range p[:n] {
		switch {
		case in.literalNext:
			in.literalNext = false
			in.pending = true
		case b == terminalLNext:
			in.literalNext = true
		case b == '\n' || b == '\r' || b == terminalEOF:
			in.pending = false
		default:
			in.pending = true
		}
	}
	return n, err
}

func (in *TerminalInput) EOF() {
	switch {
	case in.literalNext:
		// Complete a dangling VLNEXT with itself so it cannot quote VEOF.
		_, _ = in.Dst.Write([]byte{terminalLNext, terminalEOF, terminalEOF})
	case in.pending:
		_, _ = in.Dst.Write([]byte{terminalEOF, terminalEOF})
	default:
		_, _ = in.Dst.Write([]byte{terminalEOF})
	}
}

// Session attaches directly to a foreground process. A nonzero window
// requests a PTY with merged output. Input is closed when the process exits.
type Session struct {
	Internal bool         // File transfer helpers are not user commands.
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
