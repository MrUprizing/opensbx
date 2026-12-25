package docker

import (
	"context"
	"net/http"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecoveryRejectsMalformedIntentsBeforeNativeIO(t *testing.T) {
	c, f := newDockerFixture(t)
	for _, tc := range []struct {
		op   database.Operation
		want string
	}{
		{database.Operation{RuntimeKind: "other", Kind: "delete", NativeID: f.containerID}, "runtime mismatch"},
		{database.Operation{RuntimeKind: "docker", Kind: "create", NativeName: "demo"}, "ownership token"},
		{database.Operation{RuntimeKind: "docker", Kind: "restart", NativeID: f.containerID}, "deadline"},
		{database.Operation{RuntimeKind: "docker", Kind: "stop"}, "native identity"},
		{database.Operation{RuntimeKind: "docker", Kind: "unknown"}, "unknown pending operation"},
	} {
		require.ErrorContains(t, c.reconcile(t.Context(), tc.op), tc.want)
	}
	require.Empty(t, f.requests)
}

func TestRecoverGvisorRechecksOwnersAfterStartup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		failRead int32
	}{
		{"confirmed", 0, 0}, {"absent", 404, 0}, {"daemon offline", 500, 0},
		{"initial lookup", 0, 1}, {"final lookup", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			c.startup.Isolation = "gvisor"
			f.createHost.Runtime = "runsc"
			f.fail["GET /containers/container-1/json"] = tc.status
			owner := fixtureOwner("public", f.containerID, "demo")
			owner.Isolation = "gvisor"
			require.NoError(t, c.repo.CreateOwnership(owner))
			if tc.failRead > 0 {
				f.failSandboxQuery(tc.failRead)
			}
			err := c.Recover(t.Context())
			switch {
			case tc.failRead > 0:
				require.ErrorIs(t, err, errFixtureQuery)
				require.Empty(t, f.requests)
			case tc.status == 500:
				require.ErrorContains(t, err, "fixture error")
			default:
				require.NoError(t, err)
				require.Equal(t, []string{"GET /containers/container-1/json"}, f.requests)
			}
			row, err := c.repo.FindByNativeID(f.containerID)
			require.NoError(t, err)
			require.NotNil(t, row)
		})
	}
}

func TestRecoveryRetainsUnconfirmedRestart(t *testing.T) {
	for _, tc := range []struct {
		name, inspect, want string
		deferred            bool
	}{
		{"offline", "", "fixture error", true},
		{"different ID", `{"Id":"other","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}}}`, "identity mismatch", false},
		{"no state", `{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}}}`, "state is missing", false},
		{"restarting", `{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}},"State":{"Restarting":true}}`, "not settled", true},
		{"owner read", "", errFixtureQuery.Error(), false},
		{"stop failed", "", "fixture error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			id := f.containerID
			owner := fixtureOwner("public", id, "demo")
			owner.Security.ReadOnly = true
			require.NoError(t, c.repo.CreateOwnership(owner))
			deadline := time.Now().Add(time.Hour)
			op, err := c.repo.BeginOperation("docker", id, "restart", &deadline)
			require.NoError(t, err)
			if tc.name == "offline" {
				f.fail["GET /containers/container-1/json"] = 500
			} else if tc.inspect != "" {
				f.handlers["GET /containers/container-1/json"] = dockerJSON(tc.inspect)
			}
			if tc.name == "owner read" {
				f.failSandboxQuery(2)
			}
			f.fail["POST /containers/container-1/stop"] = 500
			err = c.reconcile(t.Context(), *op)
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, tc.deferred, runtimeio.IsDeferredRecovery(err))
			current, err := c.repo.FindOperation(op.ID)
			require.NoError(t, err)
			require.NotNil(t, current)
			require.True(t, current.Deadline.Equal(deadline))
			require.NotContains(t, f.requests, "POST /containers/container-1/restart")
			if tc.name != "stop failed" {
				require.NotContains(t, f.requests, "POST /containers/container-1/stop")
			}
		})
	}
}

func TestLostCreateResponseResolvesNameBeforeDeleting(t *testing.T) {
	for _, scenario := range []string{"no owner", "late owner", "foreign owner", "conflicting public ID", "attempt lookup fails", "native lookup fails", "missing ID", "bind owner fails", "bind discovery fails"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newDockerFixture(t)
			op := database.Operation{ID: "docker:attempt", Token: "attempt", PublicID: "public", NativeName: "demo-attempt", RuntimeKind: "docker", Kind: "create"}
			row := fixtureOwner(op.PublicID, f.containerID, "demo")
			row.AttemptToken = op.Token
			switch scenario {
			case "foreign owner":
				row.ID = "foreign"
				row.AttemptToken = "other"
				require.NoError(t, c.repo.CreateOwnership(row))
			case "conflicting public ID":
				op.PublicID = "different"
				require.NoError(t, c.repo.CreateOwnership(row))
			}
			require.NoError(t, c.repo.BeginCreate(op))
			switch scenario {
			case "bind owner fails", "bind discovery fails":
				if scenario == "bind owner fails" {
					require.NoError(t, c.repo.CreateOwnership(row))
				}
				require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_bind BEFORE UPDATE ON operations
					BEGIN SELECT RAISE(ABORT, 'cannot bind'); END`).Error)
			case "attempt lookup fails":
				f.failSandboxQuery(2)
			case "native lookup fails":
				f.failSandboxQuery(3)
			}
			f.handlers["GET /containers/demo-attempt/json"] = func(w http.ResponseWriter, r *http.Request) {
				if scenario == "missing ID" {
					dockerJSON(`{"Config":{"Labels":{"io.opensbx.attempt":"attempt"}},"State":{"Running":true}}`)(w, r)
					return
				}
				if scenario == "late owner" {
					assert.NoError(t, c.repo.CreateOwnership(row))
				}
				dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt"}},"State":{"Running":true}}`)(w, r)
			}
			err := c.reconcile(t.Context(), op)
			switch scenario {
			case "no owner", "late owner":
				require.NoError(t, err)
				require.Equal(t, []string{"GET /containers/demo-attempt/json", "DELETE /containers/container-1"}, f.requests)
				owner, err := c.repo.FindByNativeID(f.containerID)
				require.NoError(t, err)
				require.Nil(t, owner)
			case "attempt lookup fails", "native lookup fails":
				require.ErrorIs(t, err, errFixtureQuery)
			case "missing ID":
				require.ErrorContains(t, err, "identity is missing")
			case "bind owner fails", "bind discovery fails":
				require.ErrorContains(t, err, "cannot bind")
			default:
				require.ErrorContains(t, err, "owner does not match attempt")
			}
			if err != nil {
				require.NotContains(t, f.requests, "DELETE /containers/container-1")
			}
			pending, lookupErr := c.repo.FindOperation(op.ID)
			require.NoError(t, lookupErr)
			require.Equal(t, err != nil, pending != nil)
		})
	}
}

func TestExpirationRechecksOwnerAndCurrentDeadline(t *testing.T) {
	for _, scenario := range []string{"removed", "renewed", "lookup failed", "ephemeral", "shutdown", "closing"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newDockerFixture(t)
			id := f.containerID
			deadline := time.Now().Add(-time.Minute)
			row := fixtureOwner("public", id, "demo")
			row.ExpiresAt, row.Ephemeral = &deadline, true
			if scenario == "renewed" {
				later := time.Now().Add(time.Hour)
				row.ExpiresAt, row.Ephemeral = &later, false
			}
			if scenario != "removed" {
				require.NoError(t, c.repo.CreateOwnership(row))
			}
			c.scheduleDeadline(id, deadline, time.Hour)
			entry := c.getTimerEntry(id)
			if scenario == "lookup failed" {
				f.failSandboxQuery(2)
			}
			if scenario == "closing" {
				unlock, err := c.lifecycle.Shutdown(t.Context())
				require.NoError(t, err)
				unlock()
			}
			if scenario == "shutdown" {
				c.Shutdown(t.Context())
			} else {
				c.expire(id, entry)
			}
			current := c.getTimerEntry(id)
			switch scenario {
			case "renewed", "lookup failed":
				require.NotNil(t, current)
				require.NotSame(t, entry, current)
				require.True(t, current.expiresAt.Equal(*row.ExpiresAt))
			case "closing":
				require.Same(t, entry, current)
			case "ephemeral", "shutdown":
				require.Nil(t, current)
				require.Equal(t, []string{"GET /containers/container-1/json", "DELETE /containers/container-1"}, f.requests)
				return
			default:
				require.Nil(t, current)
			}
			require.Empty(t, f.requests)
			c.cancelTimer(id)
		})
	}
}

func TestShutdownTimeoutRetainsStopForRecovery(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.blockStopRequests = true
	c.scheduleStop(f.containerID, 60)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	c.Shutdown(ctx)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.Nil(t, c.getTimerEntry(f.containerID))
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, "stop", op.Kind)
}
