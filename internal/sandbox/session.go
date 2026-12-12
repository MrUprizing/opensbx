package sandbox

import (
	"context"
	"io"
)

type Window struct{ Width, Height uint16 }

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
