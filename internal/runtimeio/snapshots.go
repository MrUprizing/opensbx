package runtimeio

import (
	"context"
	"fmt"
	"io"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

type rootFSExporter interface {
	ExportRootFS(context.Context, string, io.Writer) (sandbox.ResourceLimits, error)
}

func (a *Adapter) ExportRootFS(ctx context.Context, id sandbox.SandboxID, dst io.Writer) (sandbox.ResourceLimits, error) {
	exporter, ok := a.engine.(rootFSExporter)
	if !ok {
		return sandbox.ResourceLimits{}, sandbox.ErrUnsupported
	}
	row, err := a.native(id)
	if err != nil {
		return sandbox.ResourceLimits{}, err
	}
	return exporter.ExportRootFS(ctx, row.RuntimeID(), dst)
}

// SnapshotOwner must run under the native lifecycle lock. A pending operation
// can outlive its caller, even while the native container appears stopped.
func SnapshotOwner(repo *database.Repository, runtime, id string) (*database.Sandbox, error) {
	row, err := repo.FindByNativeID(id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.RuntimeKind != runtime || row.AttemptToken == "" {
		return nil, sandbox.ErrNotFound
	}
	op, err := repo.Pending(runtime, id)
	if err != nil {
		return nil, err
	}
	if row.Ephemeral || row.Security == nil || op != nil {
		return nil, fmt.Errorf("%w: requires an adopted, persistent sandbox without pending operations", sandbox.ErrSnapshotConflict)
	}
	return row, nil
}
