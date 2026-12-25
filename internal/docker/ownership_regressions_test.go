package docker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestDockerRejectsForeignPauseStatsAndRenewal(t *testing.T) {
	for _, tc := range []struct{ id, token string }{
		{"other", "attempt-container-1"},
		{"container-1", ""},
		{"container-1", "other"},
	} {
		t.Run(tc.id+"/"+tc.token, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			id := f.containerID
			require.NoError(t, c.RenewExpiration(t.Context(), id, 60))
			before := c.getTimerEntry(id)
			f.handlers["GET /containers/container-1/json"] = dockerJSON(fmt.Sprintf(
				`{"Id":%q,"Config":{"Labels":{%q:%q}},"State":{"Running":true}}`, tc.id, ownerLabel, tc.token))
			require.ErrorIs(t, c.Pause(t.Context(), id), sandbox.ErrNotFound)
			require.ErrorIs(t, c.Resume(t.Context(), id), sandbox.ErrNotFound)
			stats, err := c.Stats(t.Context(), id)
			require.ErrorIs(t, err, sandbox.ErrNotFound)
			require.Zero(t, stats)
			require.ErrorIs(t, c.RenewExpiration(t.Context(), id, 120), sandbox.ErrNotFound)
			require.Same(t, before, c.getTimerEntry(id))
			row, err := c.repo.FindByNativeID(id)
			require.NoError(t, err)
			require.True(t, row.ExpiresAt.Equal(before.expiresAt))
			require.NotContains(t, f.requests, "POST /containers/container-1/pause")
			require.NotContains(t, f.requests, "POST /containers/container-1/unpause")
			require.NotContains(t, f.requests, "GET /containers/container-1/stats")
		})
	}
}

func TestDockerMissingCreateIDRetainsIntentForDiscovery(t *testing.T) {
	c, f := newDockerFixture(t)
	f.handlers["POST /containers/create"] = dockerJSON(`{}`)
	_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
	require.ErrorContains(t, err, "no container ID")
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Empty(t, ops[0].NativeID)
	require.NotEmpty(t, ops[0].Token)
	require.NotEmpty(t, ops[0].NativeName)
	require.Equal(t, "POST /containers/create", f.requests[len(f.requests)-1])
}

func TestDockerIncompleteStateCannotConfirmStart(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	f.handlers["GET /containers/container-1/json"] = dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}}}`)
	require.ErrorIs(t, c.Resume(t.Context(), id), sandbox.ErrNotPaused)
	_, err := c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.NotContains(t, f.requests, "POST /containers/container-1/start")
	_, err = c.Inspect(t.Context(), id)
	require.ErrorContains(t, err, "incomplete Docker inspection")
	_, err = c.ExecCommand(t.Context(), id, runtimeio.ExecCommandRequest{Command: "true"})
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.Empty(t, f.execCreates)
	f.handlers["GET /containers/container-1/json"] = dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}},"State":{"Running":true}}`)
	_, err = c.GetNetwork(t.Context(), id)
	require.ErrorContains(t, err, "incomplete Docker routing information")
	_, err = c.Restart(t.Context(), id)
	require.ErrorContains(t, err, "network settings")
	op, err := c.repo.Pending("docker", id)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.ErrorContains(t, c.recovery.Run(t.Context(), op.ID), "network settings")
	require.NoError(t, c.repo.ValidateOperation(*op))
}

func TestDockerStatsRejectsForeignSample(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.statsBody = `{"id":"other","pids_stats":{"current":42}}`
	stats, err := c.Stats(t.Context(), f.containerID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.Zero(t, stats)
	f.fail["GET /containers/container-1/stats"] = http.StatusInternalServerError
	stats, err = c.Stats(t.Context(), f.containerID)
	require.ErrorContains(t, err, "fixture error")
	require.Zero(t, stats)
}

func TestDockerRenewalCannotOverridePendingStop(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	require.NoError(t, c.RenewExpiration(t.Context(), id, 60))
	before := c.getTimerEntry(id)
	op, err := c.repo.BeginOperation("docker", id, "stop", nil)
	require.NoError(t, err)
	for _, running := range []bool{true, false} {
		f.running = running
		require.ErrorContains(t, c.RenewExpiration(t.Context(), id, 120), "pending stop")
		require.Same(t, before, c.getTimerEntry(id))
		require.NoError(t, c.repo.ValidateOperation(*op))
	}
}

func TestDockerRollbackRetiresOnlyConfirmedMissingCreation(t *testing.T) {
	c, f := newDockerFixture(t)
	f.responses = map[string][]int{"GET /containers/container-1/json": {500, 404}}
	_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
	require.ErrorContains(t, err, "fixture error")
	require.NotContains(t, f.requests, "DELETE /containers/container-1")
	requireNoCreatedSandbox(t, c, f.containerID)
}

func TestDockerRollbackRequiresCurrentIntent(t *testing.T) {
	c, f := newDockerFixture(t)
	f.handlers["POST /containers/container-1/start"] = func(w http.ResponseWriter, _ *http.Request) {
		if err := f.db.Exec(`UPDATE operations SET kind = 'delete' WHERE kind = 'create'`).Error; err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}
	_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
	require.ErrorContains(t, err, "changed")
	require.NotContains(t, f.requests, "DELETE /containers/container-1")
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, "delete", op.Kind)
}

func TestDockerRestartRetainsIntentWhenOwnerCannotBeReadAfterStart(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.failSandboxQuery(3)
	_, err := c.Restart(t.Context(), f.containerID)
	require.ErrorIs(t, err, errFixtureQuery)
	require.Contains(t, f.requests, "POST /containers/container-1/restart")
	require.NotContains(t, f.requests, "POST /containers/container-1/stop")
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.NoError(t, c.recovery.Run(t.Context(), op.ID))
	require.NoError(t, c.repo.RequireIdle("docker", f.containerID))
}

func TestDockerRollbackWaitsForOwnershipProof(t *testing.T) {
	c, f := newDockerFixture(t)
	f.responses = map[string][]int{"GET /containers/container-1/json": {0, 500, 500}}
	_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
	require.ErrorContains(t, err, "fixture error")
	require.NotContains(t, f.requests, "DELETE /containers/container-1")
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.NoError(t, c.recovery.Run(t.Context(), op.ID))
	require.Contains(t, f.requests, "DELETE /containers/container-1")
	requireNoCreatedSandbox(t, c, f.containerID)
}

func TestDockerStopsOwnedGuestOnPolicyDriftAfterStart(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			c, f := newDockerFixture(t)
			row := fixtureOwner("public", f.containerID, "demo")
			row.Security.ReadOnly = true
			require.NoError(t, c.repo.CreateOwnership(row))
			f.running = false
			f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
				f.mu.Lock()
				defer f.mu.Unlock()
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{%q:%q}},"State":{"Running":%t},"HostConfig":{"ReadonlyRootfs":%t},"NetworkSettings":{"Ports":{}}}`,
					row.NativeID, ownerLabel, row.AttemptToken, f.running, !f.running)
			}
			start := c.Start
			if action == "restart" {
				start = c.Restart
			}
			_, err := start(t.Context(), f.containerID)
			require.ErrorIs(t, err, sandbox.ErrUnsupported)
			require.Contains(t, f.requests, "POST /containers/container-1/"+action)
			require.Contains(t, f.requests, "POST /containers/container-1/stop")
			require.False(t, f.running)
			require.Nil(t, c.getTimerEntry(f.containerID))
			require.NoError(t, c.repo.RequireIdle("docker", f.containerID))
		})
	}
}

func TestDockerConfirmsGuestAfterMutation(t *testing.T) {
	for _, operation := range []string{"create", "start", "restart"} {
		for _, tc := range []struct {
			name, state string
			want        error
		}{
			{"missing state", `null`, sandbox.ErrNotRunning},
			{"exited", `{"Running":false}`, sandbox.ErrNotRunning},
			{"paused", `{"Running":true,"Paused":true}`, sandbox.ErrNotRunning},
			{"restarting", `{"Running":true,"Restarting":true}`, sandbox.ErrNotRunning},
			{"foreign ID", `{"Running":true}`, sandbox.ErrNotFound},
			{"foreign token", `{"Running":true}`, sandbox.ErrNotFound},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				c, f := newDockerFixture(t)
				id := f.containerID
				if operation != "create" {
					seedDockerLifecycleOwner(t, c, id)
				}
				f.running = operation == "restart"
				action := "start"
				if operation == "restart" {
					action = "restart"
				}
				mutation := "POST /containers/" + id + "/" + action
				f.handlers[mutation] = func(w http.ResponseWriter, _ *http.Request) {
					f.mu.Lock()
					defer f.mu.Unlock()
					native, token := id, f.containerLabels[ownerLabel]
					switch tc.name {
					case "foreign ID":
						native = "other"
					case "foreign token":
						token = "other"
					}
					f.handlers["GET /containers/container-1/json"] = dockerJSON(fmt.Sprintf(
						`{"Id":%q,"Config":{"Labels":{%q:%q}},"State":%s,"HostConfig":{"Memory":1073741824,"NanoCpus":1000000000},"NetworkSettings":{"Ports":{}}}`,
						native, ownerLabel, token, tc.state))
					w.WriteHeader(http.StatusNoContent)
				}
				var err error
				switch operation {
				case "create":
					_, err = c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
				case "start":
					_, err = c.Start(t.Context(), id)
				case "restart":
					_, err = c.Restart(t.Context(), id)
				}
				require.ErrorIs(t, err, tc.want)
				require.Contains(t, f.requests, mutation)
				if operation == "create" && tc.want == sandbox.ErrNotRunning {
					require.Contains(t, f.requests, "DELETE /containers/container-1")
					requireNoCreatedSandbox(t, c, id)
					return
				}
				op, err := c.repo.Pending("docker", id)
				require.NoError(t, err)
				require.NotNil(t, op)
				require.Equal(t, operation, op.Kind)
				row, err := c.repo.FindByNativeID(id)
				require.NoError(t, err)
				if operation == "create" {
					require.Nil(t, row)
					require.Nil(t, c.getTimerEntry(id))
				} else {
					require.Nil(t, row.ExpiresAt)
					require.Empty(t, row.Ports)
				}
				if tc.want == sandbox.ErrNotFound {
					require.Error(t, c.recovery.Run(t.Context(), op.ID))
				}
				require.NotContains(t, f.requests, "DELETE /containers/container-1")
				require.NotContains(t, f.requests, "POST /containers/container-1/stop")
			})
		}
	}
}

func TestDockerFileOperationsRefusePendingWork(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	_, err := c.repo.BeginOperation("docker", id, "delete", nil)
	require.NoError(t, err)
	_, err = c.ReadFile(t.Context(), id, "/file")
	require.ErrorContains(t, err, "pending delete")
	_, err = c.ListDir(t.Context(), id, "/")
	require.ErrorContains(t, err, "pending delete")
	require.ErrorContains(t, c.WriteFile(t.Context(), id, "/file", "value"), "pending delete")
	require.ErrorContains(t, c.DeleteFile(t.Context(), id, "/file"), "pending delete")
	require.Empty(t, f.requests)
}

func TestDockerFileLockCoversAttachButNotStreaming(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	attaching, releaseAttach := make(chan struct{}), make(chan struct{})
	streaming := make(chan string, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.handlers["POST /exec/exec-1/start"] = func(w http.ResponseWriter, r *http.Request) {
		close(attaching)
		select {
		case <-releaseAttach:
		case <-ctx.Done():
			return
		}
		conn, rw, ok := f.hijackExecAttach(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		payload, err := io.ReadAll(rw.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		streaming <- string(payload)
		<-ctx.Done()
	}
	done := make(chan error, 1)
	go func() { done <- c.WriteFile(ctx, id, "/dir/file", "payload") }()
	select {
	case <-attaching:
	case <-ctx.Done():
		t.Fatal("file exec never reached attach")
	}
	wait, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	require.ErrorIs(t, c.Pause(wait, id), context.DeadlineExceeded)
	close(releaseAttach)
	select {
	case input := <-streaming:
		require.Equal(t, "payload", input)
	case <-ctx.Done():
		t.Fatal("file exec never reached streaming")
	}
	require.NoError(t, c.Pause(ctx, id))
	require.Len(t, f.execCreates, 1)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}
