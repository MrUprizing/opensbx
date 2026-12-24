package applecontainer

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestInspectAndListIncludeOwnedTimingAndRejectInvalidInventory(t *testing.T) {
	payload := listJSON(fixtureID, "running", `[{"HostPort":55555,"ContainerPort":80,"Proto":"tcp"}]`)
	list := inventoryStep(payload)
	badPorts := inventoryStep(listJSON(fixtureID, "running", "[{}]"))
	c, repo, _ := lifecycleFixture(t, expectCLI(t, list, list,
		inventoryStep(strings.Replace(payload, `"CPUs":1`, `"CPUs":0`, 1)),
		inventoryStep(listJSON(fixtureID, "unrecognized", "[]")),
		inventoryStep(strings.Replace(payload, `"2026-09-26T00:00:00Z"`, `{}`, 1)),
		badPorts, badPorts, inventoryStep("{")))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	deadline := c.now().Add(time.Hour)
	c.scheduleDeadline(fixtureID, deadline, time.Hour)
	ctx := t.Context()
	detail, err := c.Inspect(ctx, fixtureID)
	require.NoError(t, err)
	require.True(t, detail.Running)
	require.Equal(t, fixtureID, detail.ID)
	require.Equal(t, &deadline, detail.ExpiresAt)
	require.Equal(t, []string{"80/tcp"}, detail.Ports)
	require.Equal(t, runtimeio.ResourceLimits{CPUs: 1, Memory: 1024}, detail.Resources)
	require.Equal(t, "2026-09-26T00:00:00Z", detail.StartedAt)
	rows, err := c.List(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, detail.ExpiresAt, rows[0].ExpiresAt)
	require.Equal(t, detail.Ports, rows[0].Ports)
	_, err = c.Inspect(ctx, fixtureID)
	require.ErrorContains(t, err, "incomplete Apple container resource")
	_, err = c.Inspect(ctx, fixtureID)
	require.ErrorContains(t, err, "unsupported container state")
	detail, err = c.Inspect(ctx, fixtureID)
	require.NoError(t, err)
	require.Empty(t, detail.StartedAt)
	_, err = c.GetNetwork(ctx, fixtureID)
	require.ErrorContains(t, err, "published port")
	_, err = c.List(ctx)
	require.ErrorContains(t, err, "published port")
	_, err = c.List(ctx)
	require.ErrorContains(t, err, "invalid container list")
}

func TestOwnershipLostDuringInventoryDoesNotExposeGuest(t *testing.T) {
	for _, method := range []string{"Inspect", "GetNetwork", "Routing"} {
		t.Run(method, func(t *testing.T) {
			row := fixtureOwner()
			r := &scriptedRunner{t: t}
			c, repo := testClient(t, r)
			require.NoError(t, repo.CreateOwnership(row))
			r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
				require.Equal(t, []string{"list", "--all", "--format", "json"}, args)
				require.NoError(t, repo.Delete(row.ID))
				_, err := io.WriteString(out, listJSON(fixtureID, "running", "[]"))
				return err
			}
			var err error
			switch method {
			case "Inspect":
				_, err = c.Inspect(t.Context(), fixtureID)
			case "GetNetwork":
				_, err = c.GetNetwork(t.Context(), fixtureID)
			case "Routing":
				_, err = c.Routing(t.Context(), fixtureID)
			}
			require.ErrorIs(t, err, sandbox.ErrNotFound)
		})
	}
}

func TestStatsRejectsFailedOrStaleSamples(t *testing.T) {
	list := inventoryStep(listJSON(fixtureID, "running", "[]"))
	const stats = "stats --no-stream --format json " + fixtureID
	const sample = `[{"id":"` + fixtureID + `","cpuUsageUsec":42,"memoryUsageBytes":10,"memoryLimitBytes":100,"numProcesses":1`
	for _, tc := range []struct {
		name, message string
		steps         []cliStep
	}{
		{"stopped", sandbox.ErrNotRunning.Error(), []cliStep{inventoryStep(listJSON(fixtureID, "stopped", "[]"))}},
		{"empty sample", "missing or invalid", []cliStep{list, {argv: stats, output: "[]"}}},
		{"second sample unavailable", "stats failed", []cliStep{list, {argv: stats, output: sample + `}]`}, {argv: stats, err: errors.New("offline")}}},
		{"guest removed", sandbox.ErrNotFound.Error(), []cliStep{list, {argv: stats, output: sample + `,"cpuUtilization":0.5}]`}, inventoryStep("[]")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo := testClient(t, expectCLI(t, tc.steps...))
			require.NoError(t, repo.CreateOwnership(fixtureOwner()))
			got, err := c.Stats(t.Context(), fixtureID)
			require.ErrorContains(t, err, tc.message)
			require.Zero(t, got)
		})
	}
}

func TestFileOperationsRejectInvalidGuestPathsBeforeInventory(t *testing.T) {
	c, _ := testClient(t, expectCLI(t))
	_, err := c.ReadFile(t.Context(), fixtureID, "")
	require.ErrorContains(t, err, "guest path")
	require.ErrorContains(t, c.DeleteFile(t.Context(), fixtureID, "bad\x00name"), "guest path")
	require.ErrorIs(t, c.WriteFile(t.Context(), fixtureID, "/tmp/bad\xff", "data"), sandbox.ErrInvalidInput)
}

func TestExportRejectsStaleTokenAndRedactsTransportErrors(t *testing.T) {
	list := inventoryStep(listJSON(fixtureID, "stopped", "[]"))
	c, repo := testClient(t, expectCLI(t, list, list, cliStep{argv: "export " + fixtureID, err: errors.New("/private/host/path")}))
	row := fixtureOwner()
	row.Security = &sandbox.SecurityPolicy{}
	row.AttemptToken = "stale"
	require.NoError(t, repo.CreateOwnership(row))
	_, err := c.ExportRootFS(t.Context(), fixtureID, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	row.AttemptToken = fixtureID
	require.NoError(t, repo.Save(row))
	limits, err := c.ExportRootFS(t.Context(), fixtureID, io.Discard)
	require.EqualError(t, err, "runtime: Apple container export: CLI execution failed")
	require.Zero(t, limits)
}
