package docker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDockerWorkingDirectoryLinks(t *testing.T) {
	c, f := newOwnedFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.checkWorkingDir(ctx, f.containerID, "/tmp"), context.Canceled)
	f.handlers["HEAD /containers/container-1/archive"] = func(w http.ResponseWriter, r *http.Request) {
		var stat container.PathStat
		switch r.URL.Query().Get("path") {
		case "/etc/os-release":
			stat.Mode, stat.LinkTarget = fs.ModeSymlink, "/usr/lib/os-release"
		case "/usr/lib/os-release":
			stat.Mode = 0644
		case "/var/link":
			stat.Mode, stat.LinkTarget = fs.ModeSymlink, "../tmp"
		case "/var/../tmp", "/tmp":
			stat.Mode = fs.ModeDir
		case "/loop":
			stat.Mode, stat.LinkTarget = fs.ModeSymlink, "/loop"
		default:
			w.WriteHeader(500)
			return
		}
		data, _ := json.Marshal(stat)
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(data))
	}
	require.ErrorIs(t, c.checkWorkingDir(t.Context(), f.containerID, "/etc/os-release"), sandbox.ErrInvalidInput)
	require.NoError(t, c.checkWorkingDir(t.Context(), f.containerID, "/var/link"))
	require.ErrorIs(t, c.checkWorkingDir(t.Context(), f.containerID, "/loop"), sandbox.ErrInvalidInput)
	f.fail["HEAD /containers/container-1/archive"] = 404
	f.fail["GET /containers/container-1/json"] = 404
	require.ErrorIs(t, c.checkWorkingDir(t.Context(), f.containerID, "/tmp"), sandbox.ErrNotFound)
}

func TestDockerRejectsBadWorkingDirectoryBeforeProbeOrPayload(t *testing.T) {
	for _, tc := range []struct {
		cwd    string
		status int
	}{
		{"relative", 0}, {"bad\x00dir", 0}, {"/missing", 404}, {"/file", 200}, {"/unavailable", 500},
	} {
		t.Run(tc.cwd, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			f.handlers["HEAD /containers/container-1/archive"] = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("path") != tc.cwd || tc.status == 0 {
					t.Errorf("unexpected stat: %v", r.URL)
					w.WriteHeader(500)
					return
				}
				// {"name":"file","mode":420}
				w.Header().Set("X-Docker-Container-Path-Stat", "eyJuYW1lIjoiZmlsZSIsIm1vZGUiOjQyMH0=")
				w.WriteHeader(tc.status)
			}
			req := runtimeio.ExecCommandRequest{Command: "pwd", Cwd: tc.cwd}
			_, err := c.ExecCommand(t.Context(), f.containerID, req)
			require.Error(t, err)
			_, sessionErr := c.Session(t.Context(), f.containerID, sandbox.ProcessRequest(req), sandbox.Session{})
			for _, got := range []error{err, sessionErr} {
				require.Error(t, got)
				if tc.status == 500 {
					require.NotErrorIs(t, got, sandbox.ErrInvalidInput)
				} else {
					require.ErrorIs(t, got, sandbox.ErrInvalidInput)
				}
				require.NotContains(t, got.Error(), "identity")
				require.NotContains(t, got.Error(), f.containerID)
			}
			require.Empty(t, f.execCreates)
			history, _, err := c.repo.FindCommandPage(f.containerID, sandbox.CommandPage{Limit: 50})
			require.NoError(t, err)
			require.Empty(t, history)
		})
	}
}

func TestDockerCommandObservedAsSoonAsHistoryIsVisible(t *testing.T) {
	c, f := newOwnedFixture(t)
	var initial database.Command
	// Inspect the observable state after commit, before SaveCommand returns.
	require.NoError(t, f.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:published", func(tx *gorm.DB) {
		if tx.Statement.Table != "commands" || tx.Error != nil {
			return
		}
		rows, _, err := c.repo.FindCommandPage(f.containerID, sandbox.CommandPage{Limit: 50})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		initial = rows[0]
		cmd, err := c.GetCommand(t.Context(), f.containerID, rows[0].ID)
		require.NoError(t, err)
		if cmd.Unobserved {
			t.Error("committed command has no observer")
		}
		if _, err := c.GetCommandLogs(t.Context(), f.containerID, cmd.ID); err != nil {
			t.Error(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := c.WaitCommand(ctx, f.containerID, cmd.ID); err != context.Canceled {
			t.Errorf("wait: %v", err)
		}
	}))
	cmd, err := c.ExecCommand(t.Context(), f.containerID, runtimeio.ExecCommandRequest{Command: "true"})
	require.NoError(t, err)
	_, err = c.WaitCommand(t.Context(), f.containerID, cmd.ID)
	require.NoError(t, err)
	require.Equal(t, cmd.ID, initial.ID)
	stale, err := c.dbCommandToDetail(initial)
	require.NoError(t, err)
	require.False(t, stale.Unobserved)
	var count int64
	require.NoError(t, f.db.Model(&database.Command{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestDockerFileErrorsClassifyGuestAndState(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.running = false
	_, err := c.ReadFile(t.Context(), f.containerID, "/tmp/example")
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.Empty(t, f.execCreates)
	require.ErrorIs(t, c.WriteFile(t.Context(), f.containerID, "/dir/", ""), sandbox.ErrInvalidInput)
	f.running = true
	f.directExecExitCode = 45
	_, err = c.ReadFile(t.Context(), f.containerID, "/tmp")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}
