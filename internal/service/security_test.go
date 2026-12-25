package service

import (
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

var allControls = sandbox.SecurityCapabilities{
	NetworkNone: true, ReadOnly: true, DropAllCapabilities: true, NoNewPrivileges: true,
	PIDs: true, BoundedTmp: true, Storage: true,
}

func TestAllowlistIsolationAndRestore(t *testing.T) {
	caps := allControls
	opts := sandbox.SecurityOptions{Network: "allowlist", Rules: sandbox.NetworkRules{AllowDomains: []string{"B.example.", "a.example", "b.example"}, DenyCIDRs: []string{"8.8.8.0/24"}}}
	_, err := resolveSecurity(opts, "compatible", 0, caps)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	caps.NetworkAllowlist = true
	for _, test := range []struct {
		min   string
		ports int
	}{{"restricted", 0}, {"compatible", 1}} {
		_, err := resolveSecurity(opts, test.min, test.ports, caps)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	p, err := resolveSecurity(opts, "compatible", 0, caps)
	require.NoError(t, err)
	require.True(t, p.Constrained())
	require.Equal(t, "a.example,b.example", p.Egress.AllowDomains)
	require.NoError(t, validateStoredPolicy(&p, "compatible", 0, caps))
	restored, err := resolveSecurity(inheritSecurity(sandbox.SecurityOptions{}, p), "compatible", 0, caps)
	require.NoError(t, err)
	require.Equal(t, p, restored)
	require.True(t, preservesSecurity(restored, p))
	restored.Egress.DenyCIDRs = ""
	require.False(t, preservesSecurity(restored, p))
	for _, network := range []string{"none", "default"} {
		target, err := resolveSecurity(inheritSecurity(sandbox.SecurityOptions{Network: network}, p), "compatible", 0, caps)
		require.NoError(t, err)
		require.Equal(t, network == "none", preservesSecurity(target, p))
	}
	p.Egress.AllowDomains = "invalid"
	require.ErrorIs(t, validateStoredPolicy(&p, "compatible", 0, caps), sandbox.ErrInvalidInput)
}

func TestImageVolumesConflictWithReadOnlyAndQuotaBeforeMaterialization(t *testing.T) {
	app, runtime, cache, _, store, platform, _ := openPreparedService(t, sandbox.Capabilities{Security: allControls})
	archive, _ := testsupport.OCIArchivePlatform(t, platform, "/data")
	const image = "example.test/team/app:volume"
	require.NoError(t, store.Import(t.Context(), archive, image, platform))
	size := int64(512)
	for _, options := range []sandbox.SecurityOptions{{Profile: "restricted"}, {StorageMiB: &size}} {
		_, err := app.Create(t.Context(), sandbox.CreateOptions{Image: image, Security: options})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
		require.ErrorContains(t, err, "volumes")
	}
	require.Zero(t, cache.materializations)
	require.Empty(t, runtime.calls)
}

func TestMinimumIsolationSurvivesOmissionsAndRejectsWeakerInputs(t *testing.T) {
	p, err := resolveSecurity(sandbox.SecurityOptions{}, "compatible", 1, sandbox.SecurityCapabilities{})
	require.NoError(t, err)
	require.Equal(t, sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"}, p)
	p, err = resolveSecurity(sandbox.SecurityOptions{}, "restricted", 0, allControls)
	require.NoError(t, err)
	require.Equal(t, sandbox.SecurityPolicy{Version: 1, Profile: "restricted", Network: "none", ReadOnly: true,
		DropAllCapabilities: true, NoNewPrivileges: true, PIDs: 128, TmpMiB: 64}, p)
	off, more, fewer := false, int64(129), int64(64)
	for _, options := range []sandbox.SecurityOptions{
		{Profile: "compatible"}, {Network: "default"}, {PIDs: &more},
		{ReadOnly: &off}, {DropAllCapabilities: &off}, {NoNewPrivileges: &off}, {StorageMiB: &more},
	} {
		_, err := resolveSecurity(options, "restricted", 0, allControls)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	p, err = resolveSecurity(sandbox.SecurityOptions{PIDs: &fewer}, "restricted", 0, allControls)
	require.NoError(t, err)
	require.Equal(t, fewer, p.PIDs)
}

func TestInvalidIsolationNeverReachesCacheOrRuntime(t *testing.T) {
	app, runtime, cache, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{})
	zero, size, overflow := int64(0), int64(2048), int64(1<<43)
	for _, tc := range []struct {
		input sandbox.SecurityOptions
		want  error
	}{
		{sandbox.SecurityOptions{Profile: "unknown"}, sandbox.ErrInvalidInput},
		{sandbox.SecurityOptions{Network: "host"}, sandbox.ErrInvalidInput},
		{sandbox.SecurityOptions{PIDs: &zero}, sandbox.ErrInvalidInput},
		{sandbox.SecurityOptions{StorageMiB: &overflow}, sandbox.ErrInvalidInput},
		{sandbox.SecurityOptions{StorageMiB: &size}, sandbox.ErrUnsupported},
		{sandbox.SecurityOptions{Profile: "restricted"}, sandbox.ErrUnsupported},
	} {
		_, err := app.Create(t.Context(), sandbox.CreateOptions{Image: "example.test/team/app:stable", Security: tc.input})
		require.ErrorIs(t, err, tc.want)
	}
	_, err := app.Create(t.Context(), sandbox.CreateOptions{Security: sandbox.SecurityOptions{Network: "none"}, Ports: []sandbox.Port{{Number: 80, Protocol: "tcp"}}})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.Zero(t, cache.materializations)
	require.Empty(t, runtime.calls)
}

func TestMinimumProfileRefusesWeakerPolicies(t *testing.T) {
	app, _, _, repo, _, _, _ := openPreparedService(t, sandbox.Capabilities{Security: allControls})
	row := database.Sandbox{NativeID: "sbx-existing", RuntimeKind: "fake", AttemptToken: "sbx-existing", Security: testsupport.CompatiblePolicy(), ID: "sbx-existing", Name: "existing"}
	require.NoError(t, repo.Save(row))
	require.Error(t, app.RequireProfile(t.Context(), "restricted"))
	p, err := resolveSecurity(sandbox.SecurityOptions{}, "restricted", 0, allControls)
	require.NoError(t, err)
	row.Security = &p
	p.NoNewPrivileges = false
	require.NoError(t, repo.Save(row))
	require.Error(t, app.RequireProfile(t.Context(), "restricted"))
	p.NoNewPrivileges = true
	require.NoError(t, repo.Save(row))
	require.NoError(t, app.RequireProfile(t.Context(), "restricted"))
	_, err = app.Create(t.Context(), sandbox.CreateOptions{Security: sandbox.SecurityOptions{Profile: "compatible"}})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}

func TestCompatibleMinimumValidatesPersistedControls(t *testing.T) {
	require.Error(t, validateStoredPolicy(nil, "compatible", 0, allControls))
	app, _, _, repo, _, _, _ := openPreparedService(t, sandbox.Capabilities{Security: allControls})
	row := database.Sandbox{ID: "existing", NativeID: "native", RuntimeKind: "fake", AttemptToken: "token"}
	restricted, err := resolveSecurity(sandbox.SecurityOptions{Profile: "restricted"}, "compatible", 0, allControls)
	require.NoError(t, err)
	for _, policy := range []sandbox.SecurityPolicy{
		{Version: 1, Profile: "restricted", Network: "default"},
		{Version: 1, Profile: "restricted", Network: "none"},
		{Version: 1, Profile: "compatible", Network: "default", PIDs: -1},
		{Version: 1, Profile: "compatible", Network: "default", StorageMiB: -1},
		{Version: 1, Profile: "compatible", Network: "default", ReadOnly: true},
	} {
		row.Security = &policy
		require.NoError(t, repo.Save(row))
		require.ErrorContains(t, app.RequireProfile(t.Context(), "compatible"), row.ID)
	}
	row.Security = &restricted
	row.Ports = database.JSONMap{"80/tcp": "31000"}
	require.NoError(t, repo.Save(row))
	require.ErrorIs(t, app.RequireProfile(t.Context(), "compatible"), sandbox.ErrInvalidInput)
	row.Ports = nil
	require.NoError(t, repo.Save(row))
	require.NoError(t, app.RequireProfile(t.Context(), "compatible"))
	app.caps.Security.PIDs = false
	require.ErrorIs(t, app.RequireProfile(t.Context(), "compatible"), sandbox.ErrUnsupported)
}
