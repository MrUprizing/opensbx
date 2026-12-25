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
