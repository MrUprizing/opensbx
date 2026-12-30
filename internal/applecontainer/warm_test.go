package applecontainer

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestExpirySampleFailureDoesNotConsumeDeadline(t *testing.T) {
	const stats = `[{"id":"` + fixtureID + `","cpuUsageUsec":2,"memoryUsageBytes":10,"memoryLimitBytes":40,"numProcesses":2}]`
	r := &synchronizedRunner{t: t}
	c, repo, db := lifecycleFixture(t, r)
	row, _ := warmFixture(c.now())
	require.NoError(t, repo.CreateOwnership(row))
	row.Publication = &sandbox.Publication{Started: c.now()}
	require.NoError(t, repo.ClaimWarm(row, false, c.now(), c.now().Add(time.Minute)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	r.run = func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		calls++
		switch calls {
		case 1:
			return io.EOF
		case 2:
			cancel()
		}
		_, err := io.WriteString(out, stats)
		return err
	}
	synctest.Test(t, func(t *testing.T) {
		c.scheduleDeadline(fixtureID, c.now().Add(time.Minute), time.Minute)
		defer c.clearTimer(fixtureID)
		entry := c.getTimerEntry(fixtureID)
		time.Sleep(time.Minute - sampleLead)
		synctest.Wait()
		require.Equal(t, 1, calls)
		c.sampleBeforeExpiry(ctx, fixtureID, entry)
		c.sampleBeforeExpiry(ctx, fixtureID, entry)
		require.Equal(t, 2, calls)
		require.NoError(t, db.Exec("CREATE TRIGGER reject BEFORE UPDATE ON sandbox_sessions BEGIN SELECT RAISE(ABORT,'disk full'); END").Error)
		c.sampleBeforeExpiry(t.Context(), fixtureID, entry)
		require.Equal(t, 3, calls)
		h, err := repo.Events("container", row.ID)
		require.NoError(t, err)
		require.Nil(t, h.Sessions[0].SampledAt)
		require.Same(t, entry, c.getTimerEntry(fixtureID))
	})
}

type counterRunner struct {
	Runner
	sample statsSample
	err    error
}

func (r *counterRunner) counters(context.Context, string) (statsSample, error) {
	return r.sample, r.err
}

func TestUsageDoesNotRetryOrTrustUnmatchedCounters(t *testing.T) {
	r := &counterRunner{Runner: expectCLI(t), err: io.EOF}
	c, _, _ := lifecycleFixture(t, r)
	_, err := c.usage(t.Context(), fixtureID)
	require.ErrorIs(t, err, io.EOF)
	r.err = nil
	r.sample = statsSample{ID: "other", CPU: new(uint64(1)), Limit: new(uint64(42)), Memory: new(uint64(12)), PIDs: new(uint64(2))}
	_, err = c.usage(t.Context(), fixtureID)
	require.Error(t, err)
	r.sample.ID = fixtureID
	usage, err := c.usage(t.Context(), fixtureID)
	require.NoError(t, err)
	require.EqualValues(t, 1000, *usage.Counters.CPUNS)
	require.EqualValues(t, 12, usage.Memory.Usage)
}

func TestWarmUsageAndRenewalDuringFinalSample(t *testing.T) {
	r := &synchronizedRunner{t: t}
	c, repo, _ := lifecycleFixture(t, r)
	row, action := warmFixture(c.now())
	require.NoError(t, repo.CreateOwnership(row))
	action.Claim, action.Resources, action.TTL, action.ProvisioningStarted = true, action.Image.Resources, time.Minute, c.now()
	var samples int
	r.run = func(ctx context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		if args[0] == "list" {
			_, err := io.WriteString(out, listJSON(fixtureID, "running", "[]"))
			return err
		}
		require.Equal(t, "stats", args[0])
		samples++
		if samples == 2 {
			// A pending observation must not prevent renewal.
			require.NoError(t, c.RenewExpiration(t.Context(), fixtureID, 180))
		}
		_, err := fmt.Fprintf(out, `[{"id":%q,"cpuUsageUsec":%d,"memoryUsageBytes":10,"memoryLimitBytes":40,"numProcesses":2}]`, fixtureID, samples*10)
		return err
	}
	require.NoError(t, c.HandleWarm(t.Context(), fixtureID, action))
	defer c.clearTimer(fixtureID)
	old := c.getTimerEntry(fixtureID)
	c.sampleBeforeExpiry(t.Context(), fixtureID, old)
	c.sampleBeforeExpiry(t.Context(), fixtureID, old)
	h, err := repo.Events("container", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Sessions, 1)
	require.Nil(t, h.Sessions[0].SampledAt)
	c.sampleBeforeExpiry(t.Context(), fixtureID, c.getTimerEntry(fixtureID))
	h, err = repo.Events("container", row.ID)
	require.NoError(t, err)
	require.Equal(t, 3, samples)
	require.EqualValues(t, 20000, *h.Sessions[0].CPUNS)
	require.Nil(t, h.Sessions[0].RXBytes)
}

func warmFixture(now time.Time) (database.Sandbox, runtimeio.WarmAction) {
	row := fixtureOwner()
	row.Warm, row.Ephemeral = true, true
	row.ExpiresAt = timePointer(now.Add(time.Hour))
	row.NativeImage, row.ImageRef = "node:24", "node"
	row.ImageRoot, row.ImageManifest = "sha256:root", "sha256:manifest"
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
			c.sampleBeforeExpiry(t.Context(), fixtureID, c.getTimerEntry(fixtureID))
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
		{"unexpected mount", strings.Replace(running, `"Resources":`, `"Mounts":[{"Destination":"/tmp","Type":{"volume":{}}}],"Resources":`, 1), sandbox.ErrUnsupported},
		{"missing guest", "[]", sandbox.ErrNotFound},
		{"stopped", listJSON(fixtureID, "stopped", "[]"), sandbox.ErrNotRunning},
		{"image changed", strings.Replace(running, "node:24", "node:25", 1), sandbox.ErrNotRunning},
		{"CPU changed", strings.Replace(running, `"CPUs":1`, `"CPUs":2`, 1), sandbox.ErrNotRunning},
		{"memory changed", strings.Replace(running, "1073741824", "536870912", 1), sandbox.ErrNotRunning},
		{"published port", listJSON(fixtureID, "running", `[{"HostPort":9000,"ContainerPort":80,"Proto":"tcp"}]`), sandbox.ErrNotRunning},
		{"different token", "", sandbox.ErrNotFound},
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
