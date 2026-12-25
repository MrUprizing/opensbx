package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	moby "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func TestBlockedExecSerializesRemoveButAllowsIndependentRenewal(t *testing.T) {
	c, f := newDockerFixture(t)
	f.probeBlock = true
	f.probeAttachEntered = make(chan struct{})
	seedDockerLifecycleOwner(t, c, "container-1")
	require.NoError(t, c.repo.CreateOwnership(fixtureOwner("public-2", "container-2", "second")))
	defer c.cancelTimer("container-2")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := c.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo"})
		result <- err
	}()
	select {
	case <-f.probeAttachEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("exec did not reach the native probe")
	}
	other, end := context.WithTimeout(t.Context(), time.Second)
	defer end()
	require.NoError(t, c.RenewExpiration(other, "container-2", 120))
	wait, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stop()
	require.ErrorIs(t, c.Remove(wait, "container-1"), context.DeadlineExceeded)
	require.NoError(t, c.repo.RequireIdle("docker", "container-1"))
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	require.NoError(t, c.Remove(t.Context(), "container-1"))
	require.ErrorIs(t, c.repo.RequireIdle("docker", "container-1"), sandbox.ErrNotFound)
}

func TestConcurrentStartsAndStaleExpirationAfterRestart(t *testing.T) {
	c, f := newDockerFixture(t)
	seedDockerLifecycleOwner(t, c, "container-1")
	f.running = false
	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, err := c.Start(t.Context(), "container-1")
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, sandbox.ErrAlreadyRunning)
	old := c.getTimerEntry("container-1")
	require.NotNil(t, old)
	_, err := c.Restart(t.Context(), "container-1")
	require.NoError(t, err)
	now := c.getTimerEntry("container-1")
	require.NotSame(t, old, now)
	c.expire("container-1", old)
	require.Same(t, now, c.getTimerEntry("container-1"))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.True(t, f.running)
	require.NotContains(t, f.requests, "POST /containers/container-1/stop")
}

func TestRecoveryDoesNotExpireRestartAgainstOldDeadline(t *testing.T) {
	c, f := newDockerFixture(t)
	old := time.Now().Add(-time.Hour)
	next := time.Now().Add(time.Hour)
	row := fixtureOwner("public", f.containerID, "demo")
	row.ExpiresAt = &old
	require.NoError(t, c.repo.CreateOwnership(row))
	_, err := c.repo.BeginOperation("docker", "container-1", "restart", &next)
	require.NoError(t, err)
	require.NoError(t, c.Recover(t.Context()))
	require.NoError(t, c.repo.RequireIdle("docker", "container-1"))
	entry := c.getTimerEntry("container-1")
	require.NotNil(t, entry)
	require.True(t, entry.expiresAt.Equal(next))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotContains(t, f.requests, "POST /containers/container-1/stop")
}

func renewalClient(t testing.TB, ids []string, inspect func(string)) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/json") {
			http.NotFound(w, r)
			return
		}
		inspect(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1.53/containers/"), "/json")
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{%q:%q}},"State":{"Running":true}}`, id, ownerLabel, "attempt-"+id)
	}))
	t.Cleanup(server.Close)
	cli, err := moby.New(moby.WithHost("tcp://"+server.Listener.Addr().String()), moby.WithScheme("http"), moby.WithAPIVersion("1.53"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	c := &Client{cli: cli, repo: database.NewRepository(db).NativeView()}
	for _, id := range ids {
		require.NoError(t, c.repo.CreateOwnership(fixtureOwner("public-"+id, id, id)))
		t.Cleanup(func() { c.cancelTimer(id) })
	}
	return c
}

func BenchmarkLifecycleRenew(b *testing.B) {
	testsupport.BenchmarkRenewal(b, func(b *testing.B, ids []string) func(string) error {
		c := renewalClient(b, ids, func(string) { time.Sleep(2 * time.Millisecond) })
		return func(id string) error { return c.RenewExpiration(b.Context(), id, 600) }
	})
}
