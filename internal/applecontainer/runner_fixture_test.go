package applecontainer

import (
	"context"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"
)

// synchronizedRunner records argv safely across concurrent backend operations.
// It accepts only commands explicitly handled by the test callback.
type synchronizedRunner struct {
	t     *testing.T
	mu    sync.Mutex
	calls [][]string
	run   func(context.Context, []string, io.Reader, io.Writer, io.Writer) error
	start func([]string, io.Reader, io.Writer, io.Writer) (Process, error)
}

func (r *synchronizedRunner) Run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	fn := r.run
	r.mu.Unlock()
	if fn == nil {
		r.t.Fatalf("unexpected CLI argv: %#v", args)
	}
	return fn(ctx, args, in, out, stderr)
}
func (r *synchronizedRunner) Start(args []string, in io.Reader, out, stderr io.Writer) (Process, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	fn := r.start
	r.mu.Unlock()
	if fn == nil {
		r.t.Fatalf("unexpected asynchronous CLI start: %#v", args)
		return nil, errors.New("unexpected Start")
	}
	return fn(args, in, out, stderr)
}
func (r *synchronizedRunner) count(args []string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, call := range r.calls {
		if reflect.DeepEqual(call, args) {
			n++
		}
	}
	return n
}
