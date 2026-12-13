//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opensbx/internal/firecracker/host"
)

func (h *harness) removeJail(t *testing.T, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := host.Request{ID: id, Token: h.jailTokens[id]}
	if _, err := host.Run(ctx, "remove", req, nil); err != nil {
		t.Errorf("remove Firecracker jail %s: %v", id, err)
		return
	}
	if err := os.RemoveAll(filepath.Join(h.data, "runtimes", "firecracker", "instances", id)); err != nil {
		t.Error(err)
	}
}
