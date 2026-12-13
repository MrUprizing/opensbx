//go:build !linux

// Package firecracker is only available on Linux KVM hosts.
package firecracker

import (
	"context"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func New(context.Context, *database.Repository, string) (runtimeio.Backend, error) {
	return nil, sandbox.ErrUnsupported
}
