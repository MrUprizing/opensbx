package docker

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

func TestCanceledAdmissionMakesNoDockerRequests(t *testing.T) {
	c, f := newOwnedFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	id := f.containerID
	_, err := c.Create(ctx, fixtureCreateRequest(t, "alpine"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Start(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Restart(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.Pause(ctx, id), context.Canceled)
	require.ErrorIs(t, c.Resume(ctx, id), context.Canceled)
	require.ErrorIs(t, c.AdoptCreation(ctx, fixtureOwner("public", id, "demo")), context.Canceled)
	require.ErrorIs(t, c.HandleWarm(ctx, id, runtimeio.WarmAction{}), context.Canceled)
	_, err = c.ExportRootFS(ctx, id, io.Discard)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.ExecCommand(ctx, id, runtimeio.ExecCommandRequest{Command: "true"})
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Session(ctx, id, sandbox.ProcessRequest{Command: "true"}, sandbox.Session{})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, f.requests)
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestUnownedContainerRefusesMutations(t *testing.T) {
	c, f := newDockerFixture(t)
	f.running = false
	id := f.containerID
	_, err := c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, c.Remove(t.Context(), id), sandbox.ErrNotFound)
	require.ErrorIs(t, c.RenewExpiration(t.Context(), id, 60), sandbox.ErrNotFound)
	require.Nil(t, c.getTimerEntry(id))
	_, err = c.Session(t.Context(), id, sandbox.ProcessRequest{}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.Inspect(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	for _, request := range f.requests {
		require.Equal(t, "GET /containers/container-1/json", request)
	}
}

func TestMissingContainerDuringLifecycle(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	f.fail["GET /containers/container-1/json"] = 404
	_, err := c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, c.Pause(t.Context(), id), sandbox.ErrNotFound)
	require.ErrorIs(t, c.Resume(t.Context(), id), sandbox.ErrNotFound)
	c.scheduleStop(id, 60)
	require.ErrorIs(t, c.Stop(t.Context(), id), sandbox.ErrNotFound)
	require.Nil(t, c.getTimerEntry(id))
	pending, err := c.repo.Pending("docker", id)
	require.NoError(t, err)
	require.Nil(t, pending)
	_, err = c.Restart(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.NoError(t, c.reconcileResource(t.Context(), id))
	require.Nil(t, c.getTimerEntry(id))
	row, err := c.repo.FindByNativeID(id)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Nil(t, row.ExpiresAt)
	require.NotContains(t, f.requests, "POST /containers/container-1/restart")
	require.NoError(t, c.Remove(t.Context(), id))
	require.NotContains(t, f.requests, "DELETE /containers/container-1")
	requireNoCreatedSandbox(t, c, id)
}

func TestStopDefersWhenOwnedContainerHasNoState(t *testing.T) {
	c, f := newOwnedFixture(t)
	const inspect = "GET /containers/container-1/json"
	f.handlers[inspect] = dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}}}`)
	err := c.Stop(t.Context(), f.containerID)
	require.True(t, runtimeio.IsDeferredRecovery(err))
	require.Equal(t, []string{inspect}, f.requests)
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	delete(f.handlers, inspect)
	require.NoError(t, c.recovery.Run(t.Context(), op.ID))
	require.NoError(t, c.repo.RequireIdle("docker", f.containerID))
}

func TestOwnershipFailurePreservesIntentWithoutMutation(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		mutate func(*Client, context.Context, string) error
	}{
		{"stop", (*Client).Stop},
		{"delete", (*Client).Remove},
	} {
		for _, failure := range []string{"foreign", "offline"} {
			t.Run(tc.kind+"/"+failure, func(t *testing.T) {
				c, f := newOwnedFixture(t)
				f.containerLabels = nil
				if failure == "offline" {
					f.fail["GET /containers/container-1/json"] = 500
				}
				err := tc.mutate(c, t.Context(), f.containerID)
				if failure == "foreign" {
					require.ErrorContains(t, err, "ownership mismatch")
				} else {
					require.True(t, runtimeio.IsDeferredRecovery(err))
				}
				op, err := c.repo.Pending("docker", f.containerID)
				require.NoError(t, err)
				require.NotNil(t, op)
				require.Equal(t, tc.kind, op.Kind)
				require.Equal(t, []string{"GET /containers/container-1/json"}, f.requests)
			})
		}
	}
}

func TestRestartRequiresDurableBootEvidence(t *testing.T) {
	c, f := newOwnedFixture(t)
	require.NoError(t, f.db.Exec(`CREATE TRIGGER reject BEFORE UPDATE OF previous_boot ON operations
		BEGIN SELECT RAISE(ABORT,'disk full'); END`).Error)
	_, err := c.Restart(t.Context(), f.containerID)
	require.ErrorContains(t, err, "disk full")
	require.Equal(t, []string{"GET /containers/container-1/json"}, f.requests)
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Empty(t, op.PreviousBoot)
}

func TestStopAndRecoveryPreserveIntentUntilDatabaseCommit(t *testing.T) {
	for _, state := range []string{"missing", "stopped", "running", "restart", "delete"} {
		t.Run(state, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			id := f.containerID
			f.running = state != "stopped"
			if state == "missing" {
				f.fail["GET /containers/container-1/json"] = 404
			}
			require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_retirement BEFORE DELETE ON operations
				BEGIN SELECT RAISE(ABORT, 'intent write failed'); END`).Error)
			switch state {
			case "restart", "delete":
				deadline := time.Now().Add(time.Hour)
				_, err := c.repo.BeginOperation("docker", id, state, &deadline)
				require.NoError(t, err)
			default:
				require.ErrorContains(t, c.Stop(t.Context(), id), "intent write failed")
			}
			require.ErrorContains(t, c.reconcileResource(t.Context(), id), "intent write failed")
			pending, err := c.repo.Pending("docker", id)
			require.NoError(t, err)
			require.NotNil(t, pending)
			require.NoError(t, f.db.Exec("DROP TRIGGER fail_retirement").Error)
			require.NoError(t, c.reconcileResource(t.Context(), id))
			pending, err = c.repo.Pending("docker", id)
			require.NoError(t, err)
			require.Nil(t, pending)
			require.Equal(t, state == "restart", c.getTimerEntry(id) != nil)
		})
	}
}

func TestCreateFailureRollsBackUnconfirmedGuest(t *testing.T) {
	for _, failure := range []string{"warning", "inspect", "policy changed", "commit"} {
		t.Run(failure, func(t *testing.T) {
			c, f := newDockerFixture(t)
			req := fixtureCreateRequest(t, "alpine")
			req.Security.ReadOnly = true
			switch failure {
			case "warning":
				f.createWarning = true
			case "inspect":
				f.responses = map[string][]int{"GET /containers/container-1/json": {500, 0}}
			case "policy changed":
				var inspected atomic.Bool
				f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
					if inspected.Swap(true) {
						f.inspectWithHostConfig(w, `{"ReadonlyRootfs":false}`)
					} else {
						f.inspectWithHostConfig(w, `{"ReadonlyRootfs":true}`)
					}
				}
			case "commit":
				req.Security.ReadOnly = false
				require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_create BEFORE INSERT ON sandboxes
					BEGIN SELECT RAISE(ABORT, 'owner write failed'); END`).Error)
			}
			_, err := c.Create(t.Context(), req)
			switch failure {
			case "inspect":
				require.ErrorContains(t, err, "fixture error")
			case "commit":
				require.ErrorContains(t, err, "owner write failed")
			default:
				require.ErrorIs(t, err, sandbox.ErrUnsupported)
			}
			require.Contains(t, f.requests, "DELETE /containers/container-1")
			if failure == "policy changed" || failure == "commit" {
				require.Contains(t, f.requests, "POST /containers/container-1/start")
			} else {
				require.NotContains(t, f.requests, "POST /containers/container-1/start")
			}
			ops, err := c.repo.Operations("docker")
			require.NoError(t, err)
			require.Empty(t, ops)
			require.Nil(t, c.getTimerEntry(f.containerID))
		})
	}
}

func TestCreateRequiresExplicitIdentitiesBeforeNativeIO(t *testing.T) {
	c, f := newDockerFixture(t)
	for _, req := range []runtimeio.CreateSandboxRequest{
		{Image: "cache", PublicID: "public"},
		{Image: "cache", ImageRoot: "root"},
	} {
		_, err := c.Create(t.Context(), req)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	require.Empty(t, f.requests)
}

func TestCreateRequiresDurableReservation(t *testing.T) {
	c, f := newOwnedFixture(t)
	req := fixtureCreateRequest(t, "alpine")
	f.failSandboxQuery(1)
	_, err := c.Create(t.Context(), req)
	require.ErrorIs(t, err, errFixtureQuery)
	req.PublicID = "public"
	_, err = c.Create(t.Context(), req)
	require.ErrorContains(t, err, "already has ownership")
	require.NotContains(t, f.requests, "POST /containers/create")
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestNameReservationDistinguishesExistingAndInFlightOwners(t *testing.T) {
	c, f := newOwnedFixture(t)
	op := database.Operation{CreatedAt: time.Now().UnixMilli(), ID: "docker:pending", RuntimeKind: "docker", PublicID: "other", Kind: "create", PublicName: "new", NativeName: "opensbx-pending", Token: "pending"}
	require.NoError(t, c.repo.BeginCreate(op))
	for _, name := range []string{"demo", "new"} {
		req := fixtureCreateRequest(t, "alpine")
		req.Name = name
		_, err := c.Create(t.Context(), req)
		require.ErrorIs(t, err, sandbox.ErrConflict)
	}
	require.NotContains(t, f.requests, "POST /containers/create")
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Equal(t, []database.Operation{op}, ops)
}

func TestCreateRollsBackWhenShutdownStartsBeforeBinding(t *testing.T) {
	c, f := newDockerFixture(t)
	f.handlers["POST /containers/create"] = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.containerLabels = map[string]string{ownerLabel: strings.TrimPrefix(r.URL.Query().Get("name"), "opensbx-")}
		f.mu.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.Shutdown(ctx)
		dockerJSON(`{"Id":"container-1"}`)(w, r)
	}
	_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
	require.ErrorContains(t, err, "shutting down")
	require.Contains(t, f.requests, "DELETE /containers/container-1")
	require.NotContains(t, f.requests, "POST /containers/container-1/start")
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestDiscardBeforeAdoption(t *testing.T) {
	for _, scenario := range []string{"direct", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newDockerFixture(t)
			adapter := runtimeio.New(c, emptyNativeCache{}, c.repo.PublicView())
			image, err := adapter.Materialize(t.Context(), sandbox.Image{RootDigest: "sha256:root", ManifestDigest: "sha256:manifest"})
			require.NoError(t, err)
			_, err = adapter.Create(t.Context(), sandbox.RunOptions{ID: "sbx-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Image: image, Security: *testsupport.CompatiblePolicy(), Timeout: time.Minute})
			require.NoError(t, err)
			id := f.containerID
			op, err := c.repo.Pending("docker", id)
			require.NoError(t, err)
			require.NotNil(t, op)
			entry := c.getTimerEntry(id)
			c.expire(id, entry)
			retry := c.getTimerEntry(id)
			require.NotNil(t, retry)
			require.NotSame(t, entry, retry)
			require.Equal(t, entry.expiresAt, retry.expiresAt)
			require.NotContains(t, f.requests, "DELETE /containers/container-1")
			if scenario == "retry" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, c.DiscardCreated(ctx, id), context.Canceled)
				require.NoError(t, c.recovery.Run(t.Context(), op.ID))
			} else {
				require.NoError(t, c.DiscardCreated(t.Context(), id))
			}
			_, tracked := c.createAttempts.Load(id)
			require.False(t, tracked)
			require.Nil(t, c.getTimerEntry(id))
			require.Contains(t, f.requests, "DELETE /containers/container-1")
			row, err := c.repo.FindByNativeID(id)
			require.NoError(t, err)
			require.Nil(t, row)
		})
	}
}
