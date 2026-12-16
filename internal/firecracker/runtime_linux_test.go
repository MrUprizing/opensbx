package firecracker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestMetadataSaveLoadRejectsMismatches(t *testing.T) {
	c, _ := testClient(t)
	created, err := c.Create(t.Context(), testRequest())
	require.NoError(t, err)
	row, err := c.owned(created.ID)
	require.NoError(t, err)
	loaded, err := c.load(row)
	require.NoError(t, err)
	require.NoError(t, c.save(loaded))
	row.AttemptToken = "foreign"
	_, err = c.load(row)
	require.ErrorContains(t, err, "ownership or configuration mismatch")
	_, err = c.owned("../invalid")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestCommandResultsAreValidatedAndClamped(t *testing.T) {
	c, _ := testClient(t)
	row := &database.Command{ID: "cmd-test", SandboxID: "sbx", StartedAt: time.Now().UnixMilli()}
	for _, result := range []*guestprotocol.Result{
		nil, {Code: -1, FinishedAt: time.Now().UnixMilli()}, {Code: 256, FinishedAt: time.Now().UnixMilli()},
		{Code: 0},
	} {
		require.Error(t, c.recordResult(row, result))
	}
	require.NoError(t, c.recordResult(row, &guestprotocol.Result{Code: 7, FinishedAt: 1}))
	require.Equal(t, 7, *row.ExitCode)
	require.GreaterOrEqual(t, *row.FinishedAt, row.StartedAt)
}

func TestIntentValidationAndDiskRevocation(t *testing.T) {
	now := time.Now()
	valid := database.Operation{RuntimeKind: kind, NativeID: "0123456789abcdef0123456789abcdef", Token: "0123456789abcdef0123456789abcdef", Kind: "start", Deadline: &now}
	require.NoError(t, validateIntent(valid))
	for _, op := range []database.Operation{
		{}, {RuntimeKind: kind, NativeID: valid.NativeID, Token: valid.Token, Kind: "start"},
		{RuntimeKind: kind, NativeID: valid.NativeID, Token: valid.Token, Kind: "unknown"},
	} {
		require.Error(t, validateIntent(op))
	}
	path := filepath.Join(t.TempDir(), "disk")
	require.ErrorIs(t, revokeDiskAccess(path), os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte("disk"), 0600))
	require.NoError(t, revokeDiskAccess(path))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink("/dev/null", path))
	require.Error(t, revokeDiskAccess(path))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0700))
	require.Error(t, revokeDiskAccess(path))
}

func TestCreationRejectsInvalidAndUnsupportedRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*runtimeio.CreateSandboxRequest)
		want error
	}{
		{"fractional cpu", func(r *runtimeio.CreateSandboxRequest) { r.Resources = &runtimeio.ResourceLimits{CPUs: 1.5} }, sandbox.ErrInvalidInput},
		{"invalid environment", func(r *runtimeio.CreateSandboxRequest) { r.Env = []string{"MISSING_EQUALS"} }, sandbox.ErrInvalidInput},
		{"storage", func(r *runtimeio.CreateSandboxRequest) { r.Security.StorageMiB = 1 }, sandbox.ErrUnsupported},
		{"network", func(r *runtimeio.CreateSandboxRequest) { r.Security.Network = "host" }, sandbox.ErrUnsupported},
		{"port", func(r *runtimeio.CreateSandboxRequest) { r.Ports = []string{"bad"} }, sandbox.ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := testClient(t)
			req := testRequest()
			tc.edit(&req)
			_, err := c.Create(t.Context(), req)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestSessionRejectsInvalidProcessAndWindowBeforeDial(t *testing.T) {
	c, _ := testClient(t)
	_, err := c.Session(t.Context(), "bad", sandbox.ProcessRequest{}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = c.Session(t.Context(), "bad", sandbox.ProcessRequest{Command: "sh"}, sandbox.Session{
		Window: sandbox.Window{Width: 80},
	})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}

func TestGuestCommandRegistrationPersistsExplicitRefusal(t *testing.T) {
	c, _ := testClient(t)
	created, err := c.Create(t.Context(), testRequest())
	require.NoError(t, err)
	g, peer := guestPipe(t, t.Context())
	go func() {
		req, readErr := guestprotocol.Read(peer)
		if readErr == nil && req.Kind == "exec" {
			_ = guestprotocol.Write(peer, guestprotocol.Failure(sandbox.ErrUnsupported))
		}
	}()
	_, err = c.registerCommand(t.Context(), g, created.ID, sandbox.ProcessRequest{Command: "missing"})
	require.Error(t, err)
	rows, err := c.repo.WithContext(t.Context()).FindCommandsBySandbox(created.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ExitCode)
	require.Equal(t, 125, *rows[0].ExitCode)
}

func TestCreateRollbackAndCreationFailureRetry(t *testing.T) {
	c, machine := testClient(t)
	machine.bootError = errors.New("boot failed")
	_, err := c.Create(t.Context(), testRequest())
	require.ErrorIs(t, err, machine.bootError)
	ops, err := c.repo.Operations(kind)
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestGuestLogReaderRejectsWrongStreamAndEmptyChunk(t *testing.T) {
	for _, frame := range []guestprotocol.Frame{{Kind: "stderr", Data: []byte("x")}, {Kind: "stdout"}} {
		g, peer := guestPipe(t, t.Context())
		go func() { _ = guestprotocol.Write(peer, frame) }()
		_, err := (&guestLogReader{guestConn: g, stream: "stdout"}).Read(make([]byte, 8))
		if len(frame.Data) == 0 {
			require.ErrorIs(t, err, io.ErrNoProgress)
		} else {
			require.Error(t, err)
		}
	}
}

func TestAttachGuestPropagatesWriterErrorsAndInvalidExit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame guestprotocol.Frame
		out   io.Writer
		want  error
	}{
		{"invalid exit", guestprotocol.Frame{Kind: "exit", Result: &guestprotocol.Result{Code: 300}}, io.Discard, nil},
		{"writer failure", guestprotocol.Frame{Kind: "stdout", Data: []byte("x")}, failingWriter{}, nil},
		{"short write", guestprotocol.Frame{Kind: "stdout", Data: []byte("x")}, shortWriter{}, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, peer := guestPipe(t, t.Context())
			go func() {
				_, _ = guestprotocol.Read(peer) // EOF from the attached input
				_ = guestprotocol.Write(peer, tc.frame)
			}()
			_, err := attachGuest(t.Context(), g, sandbox.Session{Out: tc.out})
			if tc.name == "invalid exit" {
				require.ErrorContains(t, err, "invalid session exit status")
			} else if tc.name == "writer failure" {
				require.Error(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

func TestCapabilitiesAndContextCancellation(t *testing.T) {
	c, _ := testClient(t)
	caps, err := c.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, kind, caps.Runtime)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.Capabilities(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRevokeDiskOnlyChangesPrivateInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk")
	require.NoError(t, os.WriteFile(path, []byte("disk"), 0600))
	require.NoError(t, os.Chmod(path, 0660))
	require.NoError(t, os.Link(path, path+".link"))
	require.ErrorContains(t, revokeDiskAccess(path), "private Firecracker disk")
	info, err := os.Stat(path + ".link")
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0660), info.Mode().Perm())
	require.NoError(t, os.Remove(path+".link"))
	require.NoError(t, revokeDiskAccess(path))
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
}
