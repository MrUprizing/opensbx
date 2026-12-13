package docker

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

// Keep environment-backed singleton initialization local to each constructor test.
func resetDockerSingleton(t *testing.T) {
	t.Helper()
	once, mobyClient = sync.Once{}, nil
	t.Cleanup(func() {
		if mobyClient != nil {
			_ = mobyClient.Close()
		}
		once, mobyClient = sync.Once{}, nil
	})
}

func TestNewRejectsMalformedOrRemoteDockerHost(t *testing.T) {
	for _, host := range []string{"tcp://[bad", "tcp://192.0.2.1:2375"} {
		t.Run(host, func(t *testing.T) {
			resetDockerSingleton(t)
			t.Setenv("DOCKER_HOST", host)
			c, _ := newDockerFixture(t)
			require.Panics(t, func() { New(c.repo) })
		})
	}
}

func TestNewWithIsolationPinsDaemonCapabilities(t *testing.T) {
	resetDockerSingleton(t)
	c, f := newDockerFixture(t)
	t.Setenv("DOCKER_HOST", c.cli.DaemonHost())
	t.Setenv("DOCKER_API_VERSION", "1.53")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	f.handlers["GET /info"] = dockerJSON(`{"OSType":"linux","Architecture":"x86_64","DefaultRuntime":"runc","Runtimes":{"runc":{}}}`)
	_, err := NewWithIsolation(t.Context(), c.repo, "gvisor")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	configured, err := NewWithIsolation(t.Context(), c.repo, "default")
	require.NoError(t, err)
	caps, err := configured.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, "amd64", caps.Platform.Architecture)
	require.True(t, caps.Snapshots)
	require.Equal(t, []string{"GET /info", "GET /info"}, f.requests)
}

func TestNewConstructsClientFromValidatedLoopbackEndpointWithoutConnecting(t *testing.T) {
	resetDockerSingleton(t)
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2375")
	db := database.New(":memory:")
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	client := New(database.NewRepository(db))
	if client == nil || client.cli == nil || client.repo == nil {
		t.Fatal("New() returned an incomplete Docker adapter")
	}
	if client.cli.DaemonHost() != "tcp://127.0.0.1:2375" {
		t.Fatalf("daemon host=%q", client.cli.DaemonHost())
	}
}
