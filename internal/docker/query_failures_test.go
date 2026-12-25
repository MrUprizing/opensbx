package docker

import (
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestRoutingUsesLiveMappingAndPersistedPreference(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	state, err := c.Routing(t.Context(), id)
	require.NoError(t, err)
	require.True(t, state.Running)
	require.Equal(t, "3000/tcp", state.Network.MainPort)
	require.Equal(t, "32768", state.Network.PortsMap["3000/tcp"])
	require.NoError(t, f.db.Model(&database.Sandbox{}).Where("id = ?", "public").Update("port", "8080/tcp").Error)
	f.mu.Lock()
	f.running = false
	f.mu.Unlock()
	state, err = c.Routing(t.Context(), id)
	require.NoError(t, err)
	require.False(t, state.Running)
	require.Equal(t, "8080/tcp", state.Network.MainPort)
	require.Nil(t, buildPortBindings([]string{"bad"}))
	require.Nil(t, buildExposedPorts([]string{"bad"}))
}

func TestQueriesDistinguishMissingOwnerAndRemovedContainer(t *testing.T) {
	c, f := newOwnedFixture(t)
	_, err := c.Routing(t.Context(), "missing")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ReadFile(t.Context(), "missing", "/etc/os-release")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ReadFile(t.Context(), f.containerID, "a\x00b")
	require.ErrorContains(t, err, "NUL")
	require.Empty(t, f.requests)
	f.handlers["GET /containers/json"] = dockerJSON(`[]`)
	f.fail["GET /containers/container-1/json"] = 404
	f.fail["GET /containers/container-1/stats"] = 404
	items, err := c.List(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "removed", items[0].State)
	require.Equal(t, "removed", items[0].Status)
	_, err = c.Routing(t.Context(), f.containerID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, _, err = c.ListCommands(t.Context(), f.containerID, sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.Stats(t.Context(), f.containerID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	c.startup.Isolation = "gvisor"
	_, err = c.ReadFile(t.Context(), f.containerID, "/etc/os-release")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestQueriesFailClosedWhenOwnerStorageUnavailable(t *testing.T) {
	c, f := newOwnedFixture(t)
	id := f.containerID
	require.NoError(t, c.repo.SaveCommand(database.Command{ID: "cmd", SandboxID: id}))
	_, err := c.KillCommand(t.Context(), "other", "cmd", 15)
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	db, err := f.db.DB()
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = c.Routing(t.Context(), id)
	require.ErrorContains(t, err, "database is closed")
	_, err = c.GetNetwork(t.Context(), id)
	require.ErrorContains(t, err, "database is closed")
	_, err = c.List(t.Context())
	require.ErrorContains(t, err, "database is closed")
	_, err = c.ReadFile(t.Context(), id, "/file")
	require.ErrorContains(t, err, "database is closed")
	_, err = c.GetCommand(t.Context(), id, "cmd")
	require.ErrorContains(t, err, "database is closed")
	_, err = c.KillCommand(t.Context(), id, "cmd", 15)
	require.ErrorContains(t, err, "database is closed")
	_, _, err = c.ListCommands(t.Context(), id, sandbox.CommandPage{Limit: 50})
	require.ErrorContains(t, err, "database is closed")
	require.Equal(t, []string{"GET /containers/container-1/json"}, f.requests)
}

func TestNativeOwnershipRequiredForLiveQueries(t *testing.T) {
	c, f := newOwnedFixture(t)
	for _, label := range []string{"", "unrelated-attempt"} {
		f.containerLabels[ownerLabel] = label
		_, err := c.Routing(t.Context(), f.containerID)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, err = c.GetNetwork(t.Context(), f.containerID)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, err = c.Inspect(t.Context(), f.containerID)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, err = c.ReadFile(t.Context(), f.containerID, "/etc/os-release")
		require.ErrorIs(t, err, sandbox.ErrNotFound)
	}
	require.Empty(t, f.execCreates)
}

func TestIsolationMismatchPreventsNetworkAndShellAccess(t *testing.T) {
	c, f := newOwnedFixture(t)
	c.startup.Isolation = "gvisor"
	_, err := c.GetNetwork(t.Context(), f.containerID)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = c.Session(t.Context(), f.containerID, sandbox.ProcessRequest{Command: "sh"}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.Empty(t, f.execCreates)
}

func TestCommandRegistrationRequiresEnvironmentAndDurableRecord(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"no config", sandbox.ErrNotFound.Error()},
		{"probe inspect", "fixture error"},
		{"probe still running", "before confirmed completion"},
		{"payload create", "fixture error"},
		{"save", "save command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			switch tc.name {
			case "no config":
				f.handlers["GET /containers/container-1/json"] = dockerJSON(`{"Id":"container-1","State":{"Running":true}}`)
			case "probe inspect":
				f.fail["GET /exec/exec-probe/json"] = 500
			case "probe still running":
				f.handlers["GET /exec/exec-probe/json"] = dockerJSON(`{"Running":true}`)
			case "payload create":
				f.responses = map[string][]int{"POST /containers/container-1/exec": {0, 500}}
			case "save":
				require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_command BEFORE INSERT ON commands
					BEGIN SELECT RAISE(ABORT, 'command write failed'); END`).Error)
			}
			_, err := c.ExecCommand(t.Context(), f.containerID, runtimeio.ExecCommandRequest{Command: "true"})
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, f.requests, "POST /exec/exec-1/start")
			c.commands.Range(func(key, _ any) bool {
				t.Errorf("failed registration retained observer %v", key)
				return true
			})
			items, _, err := c.repo.FindCommandPage(f.containerID, sandbox.CommandPage{Limit: 50})
			require.NoError(t, err)
			require.Empty(t, items)
		})
	}
}
