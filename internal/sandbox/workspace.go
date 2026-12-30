package sandbox

import (
	"context"
	"io"
)

// Workspace is a staged, normalized directory archive. The transport owns
// its lifetime and supplies bytes, never a path on the daemon's host.
type Workspace struct {
	Commit, Digest string
	Destination    string
	Archive        io.ReadCloser
	Size           int64
}

type WorkspaceService interface {
	CreateWorkspace(context.Context, CreateOptions, Workspace) (Created, error)
}

// WorkspaceProvisioned allows only a directory upload on an unadopted lease.
type WorkspaceProvisioned interface {
	Provisioned
	PrepareWorkspace(context.Context, Workspace) error
}
