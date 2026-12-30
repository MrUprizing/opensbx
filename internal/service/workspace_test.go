package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

type workspaceEngine struct {
	*warmEngine
	entered  chan sandbox.ProcessRequest
	release  chan int
	attempts sync.Map
}

func (e *workspaceEngine) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (runtimeio.CreateSandboxResponse, error) {
	v, err := e.warmEngine.Create(ctx, req)
	if err == nil {
		op, loadErr := e.repo.Pending("fake", v.ID)
		if loadErr != nil {
			return v, loadErr
		}
		e.attempts.Store(v.ID, *op)
	}
	return v, err
}

func (e *workspaceEngine) Session(ctx context.Context, id string, req sandbox.ProcessRequest, streams sandbox.Session) (int, error) {
	if err := runtimeio.RequireSession(ctx, e.repo, "fake", id, &e.attempts); err != nil {
		return 0, err
	}
	e.entered <- req
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case code := <-e.release:
		return code, nil
	}
}

func (e *workspaceEngine) List(ctx context.Context) ([]runtimeio.SandboxSummary, error) {
	_, rows, err := e.repo.ListInventory(ctx)
	var items []runtimeio.SandboxSummary
	for _, row := range rows {
		items = append(items, runtimeio.SandboxSummary{ID: row.NativeID, Status: "running", ExpiresAt: row.ExpiresAt})
	}
	return items, err
}

func (e *workspaceEngine) DiscardCreated(ctx context.Context, id string) error {
	op, err := e.repo.BeginOperation("fake", id, "delete", nil)
	if err != nil {
		return err
	}
	if e.removeErr != nil {
		return e.removeErr
	}
	return e.repo.DeleteOperation(*op)
}

func workspaceFixture(t *testing.T) (*Service, *workspaceEngine, *database.Repository) {
	s, f, c, repo, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "fake", Workspace: true,
		Security: sandbox.SecurityCapabilities{ReadOnly: true, BoundedTmp: true}})
	e := &workspaceEngine{warmEngine: &warmEngine{runtimeEngineFake: f, kind: "fake"}, entered: make(chan sandbox.ProcessRequest, 1), release: make(chan int, 1)}
	a := runtimeio.New(e, c, repo)
	s.Runtime, s.cache = a, a
	return s, e, repo
}

func testWorkspace() sandbox.Workspace {
	return sandbox.Workspace{Archive: io.NopCloser(strings.NewReader("data")), Destination: "/project with spaces", Size: 4}
}

type unreadyLease struct {
	sandbox.WorkspaceProvisioned // Any attempted transfer or adoption must fail the test.
}

func (unreadyLease) Sandbox() sandbox.Created {
	return sandbox.Created{ID: "public", Name: "project"}
}

func TestWorkspaceRefusesInvalidLeaseBeforeTransfer(t *testing.T) {
	s, _, repo := workspaceFixture(t)
	ctx := t.Context()
	prepare := func(ctx context.Context, lease sandbox.Provisioned) error {
		return s.prepareAndAdopt(ctx, lease, "public", sandbox.Provenance{}, testWorkspace())
	}
	require.ErrorIs(t, prepare(ctx, struct{ sandbox.Provisioned }{}), sandbox.ErrUnsupported)
	require.ErrorContains(t, prepare(ctx, unreadyLease{}), "invalid workspace creation")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, prepare(canceled, unreadyLease{}), context.Canceled)
	expired := time.Now().Add(-time.Minute)
	require.NoError(t, repo.CreateOwnership(database.Sandbox{
		ID: "public", Name: "project", RuntimeKind: "fake", NativeID: "native", AttemptToken: "native",
		ExpiresAt: &expired, Security: testsupport.CompatiblePolicy(),
	}))
	require.ErrorIs(t, prepare(ctx, unreadyLease{}), context.DeadlineExceeded)
}

func TestWorkspacePublicationAndRollback(t *testing.T) {
	for _, mode := range []string{"success", "failure", "cancel", "expire", "cleanup failure"} {
		t.Run(mode, func(t *testing.T) {
			s, e, repo := workspaceFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := sandbox.CreateOptions{Image: warmRef, Name: "project", Tags: map[string]string{"team": "api"}}
			if mode == "expire" {
				opts.Timeout = time.Second
			}
			if mode == "cleanup failure" {
				e.removeErr = errors.New("cleanup unavailable")
			}
			done := make(chan error, 1)
			var result sandbox.Created
			go func() {
				var err error
				result, err = s.CreateWorkspace(ctx, opts, testWorkspace())
				done <- err
			}()
			select {
			case req := <-e.entered:
				require.Equal(t, "/bin/sh", req.Command)
				require.NotContains(t, req.Args[1], testWorkspace().Destination)
				require.Equal(t, []string{testWorkspace().Destination, "4", "tar"}, req.Args[3:])
			case err := <-done:
				t.Fatalf("did not reach preparation: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("preparation blocked")
			}
			ops, err := repo.Operations("fake")
			require.NoError(t, err)
			require.Len(t, ops, 1)
			id := sandbox.SandboxID(ops[0].PublicID)
			checkPrivate := func() {
				t.Helper()
				items, err := s.List(ctx)
				require.NoError(t, err)
				require.Empty(t, items)
				for _, target := range []string{opts.Name, string(id), "sbx-"} {
					matches, err := s.ResolveTarget(ctx, target)
					require.NoError(t, err)
					require.Empty(t, matches)
				}
				_, err = s.Inspect(ctx, id)
				require.ErrorIs(t, err, sandbox.ErrNotFound)
				_, err = s.Route(ctx, opts.Name)
				require.Error(t, err)
				_, err = s.ExecCommand(ctx, id, sandbox.ProcessRequest{Command: "true"})
				require.ErrorIs(t, err, sandbox.ErrNotFound)
				_, err = repo.NamedOwner("fake", opts.Name)
				require.ErrorIs(t, err, sandbox.ErrConflict)
			}
			checkPrivate()
			switch mode {
			case "success":
				e.release <- 0
				require.NoError(t, <-done)
				require.Equal(t, id, result.ID)
				require.Equal(t, "running", result.State)
				meta, err := repo.Metadata(string(id))
				require.NoError(t, err)
				require.Equal(t, "workspace", meta.SourceType)
				require.Equal(t, testWorkspace().Destination, meta.Workspace.Destination)
				require.EqualValues(t, 4, meta.Workspace.SizeBytes)
				require.EqualValues(t, 900, meta.InitialTTLSeconds)
				matches, err := s.ResolveTarget(ctx, opts.Name)
				require.NoError(t, err)
				require.Equal(t, []sandbox.Identity{{ID: id, Name: opts.Name}}, matches)
				items, err := s.ListFiltered(ctx, opts.Tags)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, ops[0].Deadline.UnixNano(), items[0].ExpiresAt.UnixNano())
			case "cancel":
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			case "expire":
				require.ErrorIs(t, <-done, context.DeadlineExceeded)
			default:
				e.release <- 1
				err := <-done
				require.ErrorContains(t, err, "workspace preparation failed")
				if e.removeErr != nil {
					require.ErrorIs(t, err, e.removeErr)
					checkPrivate()
					op, err := repo.Pending("fake", ops[0].NativeID)
					require.NoError(t, err)
					require.Equal(t, "delete", op.Kind)
					require.NoError(t, repo.DeleteOperation(*op))
				}
			}
			ops, err = repo.Operations("fake")
			require.NoError(t, err)
			require.Empty(t, ops)
			if mode != "success" {
				require.Empty(t, result)
				rows, err := repo.FindAll()
				require.NoError(t, err)
				require.Empty(t, rows)
			}
		})
	}
}

func TestWorkspaceDoesNotClaimWarmGuest(t *testing.T) {
	s, e, repo := workspaceFixture(t)
	ctx := t.Context()
	stop, err := s.startWarming(ctx, false, func() bool { return false })
	require.NoError(t, err)
	t.Cleanup(stop)
	_, err = s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Warm)
	e.release <- 0
	created, err := s.CreateWorkspace(ctx, createOptions(warmRef), testWorkspace())
	require.NoError(t, err)
	require.NotEqual(t, rows[0].ID, string(created.ID))
	require.Len(t, e.entered, 1)
	require.Equal(t, 1, s.ListWarm()[0].Ready)
}

func TestWorkspaceRejectsUnsupportedSettingsBeforeNativeCreation(t *testing.T) {
	s, e, _ := workspaceFixture(t)
	ctx := t.Context()
	for _, opts := range []sandbox.CreateOptions{
		{Image: warmRef, Ports: []sandbox.Port{{Number: 3000, Protocol: "tcp"}}},
		{Image: warmRef, Security: sandbox.SecurityOptions{ReadOnly: new(true)}},
	} {
		_, err := s.CreateWorkspace(ctx, opts, testWorkspace())
		require.ErrorIs(t, err, sandbox.ErrUnsupported)
	}
	_, err := s.CreateWorkspace(ctx, createOptions(warmRef), sandbox.Workspace{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	s.caps.Workspace = false
	_, err = s.CreateWorkspace(ctx, createOptions(warmRef), testWorkspace())
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.Empty(t, e.calls)
}
