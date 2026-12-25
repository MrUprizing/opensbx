package testsupport

import "opensbx/internal/sandbox"

// CompatiblePolicy returns an independent resolved policy for an unconstrained test owner.
func CompatiblePolicy() *sandbox.SecurityPolicy {
	return &sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"}
}
