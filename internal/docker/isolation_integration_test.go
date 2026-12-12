//go:build integration

package docker

import (
	"context"
	"os"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func TestIntegrationGVisorLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// Use a dedicated connection; other tests can initialize the singleton
	// against a fixture endpoint. Never change the host's Docker configuration.
	cli, err := moby.New(moby.FromEnv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	require.NoError(t, ValidateEndpoint(cli.DaemonHost()))
	info, err := cli.Info(ctx, moby.InfoOptions{})
	if err != nil && os.Getenv("OPENSBX_REQUIRE_DOCKER_INTEGRATION") != "1" {
		t.Skipf("local Docker unavailable: %v", err)
	}
	require.NoError(t, err)
	if _, ok := info.Info.Runtimes["runsc"]; !ok {
		t.Skip("local Docker does not have runsc registered")
	}
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	c := &Client{cli: cli, repo: database.NewRepository(db).NativeView()}
	require.NoError(t, c.configureIsolation(ctx, "gvisor"))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		defer c.Shutdown(cleanup)
		rows, err := c.repo.FindAll()
		require.NoError(t, err)
		for _, row := range rows {
			require.NoError(t, c.Remove(cleanup, row.RuntimeID()))
		}
	})
	created, err := c.Create(ctx, runtimeio.CreateSandboxRequest{
		Image: "alpine:latest", Security: sandbox.SecurityPolicy{Profile: "compatible"},
	})
	require.NoError(t, err, "prepare alpine:latest in local Docker before running this test")
	check := func() {
		t.Helper()
		inspect, err := cli.ContainerInspect(ctx, created.ID, moby.ContainerInspectOptions{})
		require.NoError(t, err)
		require.Equal(t, "runsc", inspect.Container.HostConfig.Runtime)
		require.True(t, inspect.Container.State.Running)
		version, err := c.ReadFile(ctx, created.ID, "/etc/alpine-release")
		require.NoError(t, err)
		require.NotEmpty(t, version)
	}
	check()
	require.NoError(t, c.Stop(ctx, created.ID))
	_, err = c.Start(ctx, created.ID)
	require.NoError(t, err)
	check()
	_, err = c.Restart(ctx, created.ID)
	require.NoError(t, err)
	require.NoError(t, c.Recover(ctx))
	check()
}
