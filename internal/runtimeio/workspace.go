package runtimeio

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"
)

type sessionEngine interface {
	Session(context.Context, string, sandbox.ProcessRequest, sandbox.Session) (int, error)
}

// Only the private creation lease can attach this key. No transport-supplied
// command, environment, callback or terminal option enters this session.
type workspaceKey struct{}

func (p *provisioned) PrepareWorkspace(ctx context.Context, w sandbox.Workspace) error {
	engine, ok := p.a.engine.(sessionEngine)
	if !ok {
		return sandbox.ErrUnsupported
	}
	req := sandbox.ProcessRequest{Command: "/bin/sh", Args: []string{
		"-c", transfer.PutScript, "opensbx-transfer", w.Destination, strconv.FormatInt(w.Size, 10), "tar",
	}}
	ctx = context.WithValue(ctx, workspaceKey{}, p.public)
	code, err := engine.Session(ctx, p.native, req, sandbox.Session{Input: w.Archive, Out: io.Discard, Err: io.Discard})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("guest transfer exited with status %d; check destination, permissions and guest utilities", code)
	}
	return ctx.Err()
}

// RequireSession runs under the native lock before process registration.
// A private upload needs both the live creation attempt and its exact durable
// intent. A recovered, retired or replaced attempt cannot authorize it.
func RequireSession(ctx context.Context, repo *database.Repository, runtime, id string, attempts *sync.Map) error {
	repo = repo.WithContext(ctx)
	public, preparing := ctx.Value(workspaceKey{}).(sandbox.SandboxID)
	if !preparing {
		return repo.RequireIdle(runtime, id)
	}
	value, _ := attempts.Load(id)
	op, ok := value.(database.Operation)
	if !ok || op.Kind != "create" || op.PublicID != string(public) || op.NativeID != id || op.RuntimeKind != runtime {
		return sandbox.ErrConflict
	}
	if op.Deadline == nil || !time.Now().Before(*op.Deadline) {
		return context.DeadlineExceeded
	}
	return repo.ValidatePreparation(op)
}
