package runtimeio

import (
	"context"
	"opensbx/internal/testsupport"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

type warmEngine struct {
	*engineFake
	actions []WarmAction
}

func (e *warmEngine) HandleWarm(_ context.Context, id string, action WarmAction) error {
	e.call("warm", id)
	e.actions = append(e.actions, action)
	return nil
}

func TestWarmAdapterForwardsOnlyPrivateReserves(t *testing.T) {
	a, engine, _, r := newAdapterFixture(t)
	ctx := t.Context()
	image := sandbox.WarmImage{Ref: "node", Root: "root", Manifest: "manifest"}
	resources := sandbox.ResourceLimits{CPUs: 2, MemoryMB: 2048}
	require.ErrorIs(t, a.CheckWarm(ctx, "reserve", image), sandbox.ErrUnsupported)
	warm := &warmEngine{engineFake: engine}
	a.engine = warm
	require.NoError(t, r.CreateOwnership(database.Sandbox{RuntimeKind: "fake", AttemptToken: "ordinary", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "ordinary"}))
	require.NoError(t, r.CreateOwnership(database.Sandbox{RuntimeKind: "fake", AttemptToken: engine.nativeID, Security: testsupport.CompatiblePolicy(), ID: "reserve", NativeID: engine.nativeID, Warm: true, Ephemeral: true}))
	for _, id := range []sandbox.SandboxID{"missing", "public", sandbox.SandboxID(engine.nativeID)} {
		require.ErrorIs(t, a.DiscardWarm(ctx, id), sandbox.ErrNotFound)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, a.CheckWarm(canceled, "reserve", image), context.Canceled)
	require.Empty(t, engine.calls)
	require.NoError(t, a.CheckWarm(ctx, "reserve", image))
	require.NoError(t, a.ClaimWarm(ctx, "reserve", image, sandbox.CreateOptions{Resources: resources}, true))
	require.NoError(t, a.ClaimWarm(ctx, "reserve", image, sandbox.CreateOptions{Resources: resources, Timeout: time.Minute}, false))
	require.NoError(t, a.DiscardWarm(ctx, "reserve"))
	require.Equal(t, []WarmAction{
		{ID: "reserve", Image: image},
		{ID: "reserve", Image: image, Resources: resources, Claim: true, Ephemeral: true, TTL: DefaultTTL},
		{ID: "reserve", Image: image, Resources: resources, Claim: true, TTL: time.Minute},
		{ID: "reserve", Discard: true},
	}, warm.actions)
	for _, call := range engine.calls {
		require.Equal(t, engine.nativeID, call.id)
	}
}

func TestWarmOwnerRevalidatesBeforeReuseButAllowsStaleDiscard(t *testing.T) {
	r, _ := runtimeRepository(t)
	now := time.Now().UTC()
	expires := now.Add(time.Minute)
	image := sandbox.WarmImage{Ref: "node", Root: "root", Manifest: "manifest", Isolation: "default",
		Policy: sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none"}}
	action := WarmAction{ID: "reserve", Image: image, Claim: true}
	row := database.Sandbox{ID: "reserve", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
		Warm: true, Ephemeral: true, ImageRef: image.Ref, ImageRoot: image.Root, ImageManifest: image.Manifest,
		Security: &image.Policy, Isolation: image.Isolation, ExpiresAt: &expires}
	require.NoError(t, r.CreateOwnership(row))
	got, err := action.Owner(r, "docker", "native", now)
	require.NoError(t, err)
	require.Equal(t, &row, got)
	_, err = action.Owner(r, "docker", "native", expires)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = action.Owner(r.WithContext(ctx), "docker", "native", now)
	require.ErrorIs(t, err, context.Canceled)

	discard := WarmAction{ID: action.ID, Discard: true}
	for _, tc := range []struct {
		name   string
		change func(*database.Sandbox)
	}{
		{"policy changed", func(s *database.Sandbox) { s.Security = testsupport.CompatiblePolicy() }},
		{"manifest changed", func(s *database.Sandbox) { s.ImageManifest = "different" }},
		{"published ports", func(s *database.Sandbox) { s.Ports = database.JSONMap{"80/tcp": "1234"} }},
		{"deadline missing", func(s *database.Sandbox) { s.ExpiresAt = nil }},
		{"failed recovery", func(s *database.Sandbox) { s.RecoveryError = "failed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := row
			tc.change(&stale)
			require.NoError(t, r.Save(stale))
			_, err := action.Owner(r, "docker", "native", now)
			require.ErrorIs(t, err, sandbox.ErrNotRunning)
			owner, err := discard.Owner(r, "docker", "native", now)
			require.NoError(t, err)
			require.Equal(t, &stale, owner)
		})
	}
	require.NoError(t, r.Save(row))
	_, err = r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	_, err = action.Owner(r, "docker", "native", now)
	require.ErrorContains(t, err, "pending delete")
	row.Warm = false
	require.NoError(t, r.Save(row))
	_, err = discard.Owner(r, "docker", "native", now)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}
