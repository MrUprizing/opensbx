package service

import (
	"context"
	"errors"
	"testing"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

type runRuntime struct {
	sandbox.Runtime
	session func(context.Context, sandbox.SandboxID, sandbox.ProcessRequest, sandbox.Session) (int, error)
	remove  func(context.Context, sandbox.SandboxID) error
}

func (r runRuntime) Session(ctx context.Context, id sandbox.SandboxID, req sandbox.ProcessRequest, streams sandbox.Session) (int, error) {
	return r.session(ctx, id, req, streams)
}

func (r runRuntime) Remove(ctx context.Context, id sandbox.SandboxID) error {
	return r.remove(ctx, id)
}

func TestRunClaimsEphemeralBeforeReadyAndCleansUpAfterExit(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	id := sandbox.SandboxID(rows[0].ID)
	req := sandbox.ProcessRequest{Command: "build", Args: []string{"--release"}}
	var events []string
	streams := sandbox.Session{Window: sandbox.Window{Width: 80, Height: 24}, Ready: func() error {
		events = append(events, "ready")
		row, err := s.repo.FindByID(string(id))
		require.NoError(t, err)
		require.True(t, row.Ephemeral)
		require.False(t, row.Warm)
		return nil
	}}
	adapter := s.Runtime
	s.Runtime = runRuntime{
		Runtime: adapter,
		session: func(_ context.Context, got sandbox.SandboxID, process sandbox.ProcessRequest, io sandbox.Session) (int, error) {
			events = append(events, "session")
			require.Equal(t, id, got)
			require.Equal(t, req, process)
			require.Equal(t, streams.Window, io.Window)
			return 17, nil
		},
		remove: func(ctx context.Context, got sandbox.SandboxID) error {
			events = append(events, "remove")
			require.Equal(t, id, got)
			return adapter.Remove(ctx, got)
		},
	}
	code, err := s.Run(ctx, createOptions(warmRef), req, streams)
	require.NoError(t, err)
	require.Equal(t, 17, code)
	require.Equal(t, []string{"ready", "session", "remove"}, events)
	row, err := s.repo.FindByID(string(id))
	require.NoError(t, err)
	require.Nil(t, row)
	batch, err := s.RuntimeEvents(ctx, nil)
	require.NoError(t, err)
	require.Len(t, batch.Events, 3)
	require.Equal(t, "command.completed", batch.Events[1].Type)
	require.Equal(t, 17, *batch.Events[1].ExitCode)
	require.Empty(t, batch.Events[1].CommandID)
}

func TestRunFailureBoundaries(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := (&Service{}).Session(ctx, "source", sandbox.ProcessRequest{}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)

	readyErr, cleanupErr := errors.New("observer disconnected"), errors.New("runtime busy")
	var removals int
	s.Runtime = runRuntime{
		Runtime: s.Runtime,
		session: func(context.Context, sandbox.SandboxID, sandbox.ProcessRequest, sandbox.Session) (int, error) {
			t.Fatal("session started before readiness")
			return 0, nil
		},
		remove: func(cleanup context.Context, id sandbox.SandboxID) error {
			removals++
			require.NoError(t, cleanup.Err())
			_, bounded := cleanup.Deadline()
			require.True(t, bounded)
			return cleanupErr
		},
	}
	streams := sandbox.Session{Ready: func() error {
		cancel()
		return readyErr
	}}
	_, err = s.Run(ctx, createOptions("missing:local"), sandbox.ProcessRequest{}, streams)
	require.ErrorIs(t, err, sandbox.ErrImageNotFound)
	require.Zero(t, removals)
	require.NoError(t, ctx.Err())
	_, err = s.Run(ctx, createOptions(warmRef), sandbox.ProcessRequest{}, streams)
	require.ErrorIs(t, err, readyErr)
	require.ErrorIs(t, err, cleanupErr)
	require.Equal(t, 1, removals)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Ephemeral)
}
