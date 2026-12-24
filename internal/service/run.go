package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/sandbox"
)

func (s *Service) Session(ctx context.Context, id sandbox.SandboxID, req sandbox.ProcessRequest, streams sandbox.Session) (int, error) {
	runtime, ok := s.Runtime.(sandbox.SessionRuntime)
	if !ok {
		return 0, sandbox.ErrUnsupported
	}
	return runtime.Session(ctx, id, req, streams)
}

// Run owns the sandbox, unlike an exec observer. Persisting that distinction
// at creation covers even a crash between adoption and the first exec.
func (s *Service) Run(ctx context.Context, opts sandbox.CreateOptions, req sandbox.ProcessRequest, streams sandbox.Session) (code int, result error) {
	created, err := s.provision(ctx, opts, provisionRequest{ephemeral: true})
	if err != nil {
		return 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.Remove(cleanup, created.ID); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			result = errors.Join(result, fmt.Errorf("cleanup of ephemeral sandbox %s is pending: %w", created.ID, err))
		}
	}()
	if streams.Ready != nil {
		if err := streams.Ready(); err != nil {
			return 0, err
		}
	}
	return s.Session(ctx, created.ID, req, streams)
}
