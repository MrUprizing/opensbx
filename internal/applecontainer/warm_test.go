package applecontainer

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func warmFixture(now time.Time) (database.Sandbox, runtimeio.WarmAction) {
	row := fixtureOwner()
	row.Warm, row.Ephemeral = true, true
	row.ExpiresAt = timePointer(now.Add(time.Hour))
	row.NativeImage, row.ImageRef = "node:24", "node"
	row.ImageRoot, row.ImageManifest = "sha256:root", "sha256:manifest"
	row.Security = &sandbox.SecurityPolicy{Version: 1, Profile: "compatible"}
	image := sandbox.WarmImage{
		Ref: row.ImageRef, Root: row.ImageRoot, Manifest: row.ImageManifest, Policy: *row.Security,
		Resources: sandbox.ResourceLimits{CPUs: 1, MemoryMB: 1024},
	}
	return row, runtimeio.WarmAction{ID: sandbox.SandboxID(row.ID), Image: image}
}

func TestHandleWarmCheckClaimAndStaleDiscard(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		name := "persistent"
		if ephemeral {
			name = "ephemeral"
		}
		t.Run(name, func(t *testing.T) {
			list := inventoryStep(listJSON(fixtureID, "running", "[]"))
			c, repo, _ := lifecycleFixture(t, expectCLI(t, list, list))
			row, action := warmFixture(c.now())
			require.NoError(t, repo.CreateOwnership(row))
			c.scheduleDeadline(fixtureID, *row.ExpiresAt, time.Hour)
			idle := c.getTimerEntry(fixtureID)
			require.NoError(t, c.HandleWarm(t.Context(), fixtureID, action))
			require.Same(t, idle, c.getTimerEntry(fixtureID))
			visible, err := c.List(t.Context())
			require.NoError(t, err)
			require.Empty(t, visible)

			action.Claim, action.Ephemeral = true, ephemeral
			action.Resources, action.TTL = action.Image.Resources, 12*time.Minute
			require.NoError(t, c.HandleWarm(t.Context(), fixtureID, action))
			want := c.now().Add(action.TTL)
			require.Equal(t, want, expirationDeadline(c.getTimerEntry(fixtureID)))
			c.expireLocked(t.Context(), fixtureID, idle)
			require.ErrorIs(t, c.HandleWarm(t.Context(), fixtureID, action), sandbox.ErrNotFound)
			discard := runtimeio.WarmAction{ID: action.ID, Discard: true}
			require.ErrorIs(t, c.HandleWarm(t.Context(), fixtureID, discard), sandbox.ErrNotFound)
			claimed, err := repo.FindByID(row.ID)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.False(t, claimed.Warm)
			require.Equal(t, ephemeral, claimed.Ephemeral)
			require.Equal(t, &want, claimed.ExpiresAt)
			require.Equal(t, row.AttemptToken, claimed.AttemptToken)
		})
	}
}

func TestHandleWarmRejectsDriftBeforeTransfer(t *testing.T) {
	running := listJSON(fixtureID, "running", "[]")
	for _, tc := range []struct {
		name, inventory string
		want            error
	}{
		{"expired", "", sandbox.ErrNotRunning},
		{"wrong public ID", "", sandbox.ErrNotFound},
		{"different policy", "", sandbox.ErrNotRunning},
		{"missing guest", "[]", sandbox.ErrNotFound},
		{"stopped", listJSON(fixtureID, "stopped", "[]"), sandbox.ErrNotRunning},
		{"image changed", strings.Replace(running, "node:24", "node:25", 1), sandbox.ErrNotRunning},
		{"CPU changed", strings.Replace(running, `"CPUs":1`, `"CPUs":2`, 1), sandbox.ErrNotRunning},
		{"memory changed", strings.Replace(running, "1073741824", "536870912", 1), sandbox.ErrNotRunning},
		{"published port", listJSON(fixtureID, "running", `[{"HostPort":9000,"ContainerPort":80,"Proto":"tcp"}]`), sandbox.ErrNotRunning},
		{"different token", running, sandbox.ErrNotRunning},
		{"missing native image", running, sandbox.ErrNotRunning},
		{"different request", running, sandbox.ErrNotRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []cliStep
			if tc.inventory != "" {
				steps = append(steps, inventoryStep(tc.inventory))
			}
			c, repo, _ := lifecycleFixture(t, expectCLI(t, steps...))
			row, action := warmFixture(c.now())
			action.Claim, action.Resources, action.TTL = true, action.Image.Resources, time.Minute
			switch tc.name {
			case "expired":
				row.ExpiresAt = timePointer(c.now())
			case "wrong public ID":
				action.ID = "other"
			case "different policy":
				action.Image.Policy.ReadOnly = true
			case "different token":
				row.AttemptToken = "other"
			case "missing native image":
				row.NativeImage = ""
			case "different request":
				action.Resources.CPUs++
			}
			require.NoError(t, repo.CreateOwnership(row))
			require.ErrorIs(t, c.HandleWarm(t.Context(), fixtureID, action), tc.want)
			stored, err := repo.FindByID(row.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.True(t, stored.Warm && stored.Ephemeral)
			require.Equal(t, row.ExpiresAt, stored.ExpiresAt)
			require.Nil(t, c.getTimerEntry(fixtureID))
		})
	}
}

func TestHandleWarmExpiresDuringInventoryThenDiscards(t *testing.T) {
	r := expectCLI(t, inventoryStep(listJSON(fixtureID, "running", "[]")),
		inventoryStep(listJSON(fixtureID, "stopped", "[]")), cliStep{argv: "delete --force " + fixtureID})
	c, repo, _ := lifecycleFixture(t, r)
	row, action := warmFixture(c.now())
	require.NoError(t, repo.CreateOwnership(row))
	c.scheduleDeadline(fixtureID, *row.ExpiresAt, time.Hour)
	idle := c.getTimerEntry(fixtureID)
	run := r.run
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		c.now = func() time.Time { return *row.ExpiresAt }
		return run(args, in, out, stderr)
	}
	action.Claim, action.Resources, action.TTL = true, action.Image.Resources, time.Minute
	require.ErrorIs(t, c.HandleWarm(t.Context(), fixtureID, action), sandbox.ErrNotFound)
	require.Same(t, idle, c.getTimerEntry(fixtureID))
	require.NoError(t, c.HandleWarm(t.Context(), fixtureID, runtimeio.WarmAction{ID: action.ID, Discard: true}))
	stored, err := repo.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, stored)
	require.Nil(t, c.getTimerEntry(fixtureID))
}
