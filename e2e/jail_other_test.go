//go:build e2e && !linux

package e2e_test

import "testing"

func (h *harness) removeJail(t *testing.T, id string) {
	t.Errorf("cannot clean Firecracker jail %s outside Linux", id)
}
