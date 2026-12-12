package service

import (
	"testing"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestSnapshotSecurityOverridesCannotRelaxSource(t *testing.T) {
	caps := sandbox.SecurityCapabilities{NetworkNone: true, DropAllCapabilities: true, NoNewPrivileges: true,
		PIDs: true, Storage: true, ReadOnly: true, BoundedTmp: true}
	base := sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none", PIDs: 20,
		StorageMiB: 32, DropAllCapabilities: true, NoNewPrivileges: true}
	for _, opts := range []sandbox.SecurityOptions{
		{Network: "default"}, {PIDs: new(int64(21))}, {StorageMiB: new(int64(33))},
		{DropAllCapabilities: new(false)}, {NoNewPrivileges: new(false)},
	} {
		p, err := resolveSecurity(inheritSecurity(opts, base), "", 0, caps)
		require.NoError(t, err)
		require.False(t, preservesSecurity(p, base))
	}
	p, err := resolveSecurity(inheritSecurity(sandbox.SecurityOptions{}, base), "", 0, caps)
	require.NoError(t, err)
	require.Equal(t, base, p)
	p, err = resolveSecurity(inheritSecurity(sandbox.SecurityOptions{Profile: "restricted"}, base), "restricted", 0, caps)
	require.NoError(t, err)
	require.True(t, preservesSecurity(p, base))
	require.EqualValues(t, 20, p.PIDs)
	require.True(t, p.ReadOnly)
	_, err = resolveSecurity(inheritSecurity(sandbox.SecurityOptions{}, base), "restricted", 0, caps)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}
