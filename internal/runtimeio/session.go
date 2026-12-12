package runtimeio

import (
	"context"
	"opensbx/internal/sandbox"
)

func (a *Adapter) Session(ctx context.Context, id sandbox.SandboxID, req sandbox.ProcessRequest, session sandbox.Session) (int, error) {
	engine, ok := a.engine.(interface {
		Session(context.Context, string, sandbox.ProcessRequest, sandbox.Session) (int, error)
	})
	if !ok {
		return 0, sandbox.ErrUnsupported
	}
	row, err := a.native(id)
	if err != nil {
		return 0, err
	}
	return engine.Session(ctx, row.RuntimeID(), req, session)
}
