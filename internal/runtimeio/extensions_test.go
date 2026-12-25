package runtimeio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"opensbx/internal/testsupport"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/egress"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

type streamingEngine struct{ *engineFake }

type recoveringRelay struct {
	streamingEngine
	egress.Manager
	inspectErr, stopErr error
}

func (r *recoveringRelay) Inspect(ctx context.Context, id string) (SandboxDetail, error) {
	if r.inspectErr != nil {
		return SandboxDetail{}, r.inspectErr
	}
	return r.engineFake.Inspect(ctx, id)
}

func (r *recoveringRelay) Stop(ctx context.Context, id string) error {
	if r.stopErr != nil {
		return r.stopErr
	}
	return r.engineFake.Stop(ctx, id)
}

func TestEgressRecoveryErrors(t *testing.T) {
	a, engine, _, repo := newAdapterFixture(t)
	require.NoError(t, a.RestoreEgress(t.Context()))
	r := &recoveringRelay{streamingEngine: streamingEngine{engine}}
	a.engine = r
	defer a.CloseEgress()
	p := testsupport.CompatiblePolicy()
	p.Network, p.Egress.AllowDomains = "allowlist", "ok.example"
	require.NoError(t, repo.Save(database.Sandbox{RuntimeKind: "fake", AttemptToken: "token", Security: p, ID: "public", NativeID: engine.nativeID, ExpiresAt: new(time.Now().Add(time.Minute))}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.RestoreEgress(ctx), context.Canceled)
	r.inspectErr = sandbox.ErrNotFound
	require.NoError(t, a.RestoreEgress(t.Context()))
	r.inspectErr = sandbox.ErrUnsupported
	require.ErrorIs(t, a.RestoreEgress(t.Context()), sandbox.ErrUnsupported)
	require.Empty(t, engine.calls)
	r.inspectErr = nil
	r.stopErr = errors.New("stop failed")
	err := a.RestoreEgress(t.Context())
	require.ErrorIs(t, err, r.stopErr)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorContains(t, err, "public")
}

func TestRelayRecoveryRequiresReadableIntents(t *testing.T) {
	repo, db := runtimeRepository(t)
	p := testsupport.CompatiblePolicy()
	p.Network, p.Egress.AllowDomains = "allowlist", "ok.example"
	require.NoError(t, repo.Save(database.Sandbox{RuntimeKind: "fake", AttemptToken: "token", Security: p, ID: "public", NativeID: "native", ExpiresAt: new(time.Now().Add(time.Minute))}))
	require.NoError(t, db.Migrator().DropTable(&database.Operation{}))
	r := &recoveringRelay{streamingEngine: streamingEngine{&engineFake{}}}
	a := New(r, nil, repo)
	require.Error(t, a.RestoreEgress(t.Context()))
	require.Empty(t, r.calls)
}

func TestRestoreOnlyCommittedRunningEgress(t *testing.T) {
	for _, state := range []string{"expired", "ephemeral", "pending", "paused", "stopped", "running"} {
		t.Run(state, func(t *testing.T) {
			a, engine, _, repo := newAdapterFixture(t)
			a.engine = &recoveringRelay{streamingEngine: streamingEngine{engine}}
			defer a.CloseEgress()
			p := testsupport.CompatiblePolicy()
			p.Network, p.Egress.AllowDomains = "allowlist", "ok.example"
			at := time.Now().Add(time.Minute)
			if state == "expired" {
				at = at.Add(-2 * time.Minute)
			}
			id := engine.nativeID
			require.NoError(t, repo.Save(database.Sandbox{RuntimeKind: "fake", AttemptToken: id, Security: p, ID: "public", NativeID: id, ExpiresAt: &at, Ephemeral: state == "ephemeral"}))
			if state == "pending" {
				_, err := repo.BeginOperation("fake", id, "stop", nil)
				require.NoError(t, err)
			}
			engine.inspectRow = &SandboxDetail{ID: id, Status: state, Running: state != "stopped"}
			require.NoError(t, a.RestoreEgress(t.Context()))
			switch state {
			case "paused", "stopped":
				require.Equal(t, []engineCall{{"inspect", id}}, engine.calls)
			case "running":
				// The fake sends garbage instead of the readiness frame.
				require.Equal(t, []engineCall{{"inspect", id}, {"session", id}, {"stop", id}}, engine.calls)
			default:
				require.Empty(t, engine.calls)
			}
		})
	}
}

func (e streamingEngine) Session(_ context.Context, id string, req sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	e.call("session", id)
	_, err := io.WriteString(s.Out, req.Command)
	return 17, err
}

func (e streamingEngine) ExportRootFS(_ context.Context, id string, dst io.Writer) (sandbox.ResourceLimits, error) {
	e.call("export", id)
	_, err := io.WriteString(dst, "rootfs")
	return sandbox.ResourceLimits{MemoryMB: 512}, err
}

func TestOptionalStreamsRequirePublicOwnershipAndForwardNativeID(t *testing.T) {
	a, engine, _, r := newAdapterFixture(t)
	ctx := t.Context()
	var out bytes.Buffer
	session := sandbox.Session{Out: &out}
	req := sandbox.ProcessRequest{Command: "whoami"}
	require.NoError(t, r.Save(database.Sandbox{RuntimeKind: "fake", AttemptToken: engine.nativeID, Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: engine.nativeID}))
	_, err := a.Session(ctx, "public", req, session)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = a.ExportRootFS(ctx, "public", &out)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	a.engine = streamingEngine{engine}
	require.NoError(t, r.Save(database.Sandbox{RuntimeKind: "fake", AttemptToken: "warm", Security: testsupport.CompatiblePolicy(), ID: "reserve", NativeID: "warm", Warm: true}))
	for _, id := range []sandbox.SandboxID{"reserve", sandbox.SandboxID(engine.nativeID)} {
		_, err = a.Session(ctx, id, req, session)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, err = a.ExportRootFS(ctx, id, &out)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
	}
	require.Empty(t, engine.calls)
	exit, err := a.Session(ctx, "public", req, session)
	require.NoError(t, err)
	require.Equal(t, 17, exit)
	require.Equal(t, req.Command, out.String())
	out.Reset()
	limits, err := a.ExportRootFS(ctx, "public", &out)
	require.NoError(t, err)
	require.Equal(t, sandbox.ResourceLimits{MemoryMB: 512}, limits)
	require.Equal(t, "rootfs", out.String())
	require.Equal(t, []engineCall{{"session", engine.nativeID}, {"export", engine.nativeID}}, engine.calls)
}

func TestSnapshotOwnerRequiresAdoptedIdlePersistentSandbox(t *testing.T) {
	r, db := runtimeRepository(t)
	row := database.Sandbox{Isolation: "default", ID: "public", NativeID: "native", RuntimeKind: "docker",
		AttemptToken: "token", Security: testsupport.CompatiblePolicy()}
	for _, tc := range []struct {
		name   string
		change func(*database.Sandbox)
		want   error
	}{
		{"other runtime", func(s *database.Sandbox) { s.RuntimeKind = "container" }, sandbox.ErrNotFound},
		{"ephemeral", func(s *database.Sandbox) { s.Ephemeral = true }, sandbox.ErrSnapshotConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := row
			tc.change(&invalid)
			require.NoError(t, r.Save(invalid))
			got, err := SnapshotOwner(r, "docker", "native")
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, got)
		})
	}
	require.NoError(t, r.Save(row))
	got, err := SnapshotOwner(r, "docker", "native")
	require.NoError(t, err)
	require.Equal(t, &row, got)
	_, err = r.BeginOperation("docker", "native", "stop", nil)
	require.NoError(t, err)
	_, err = SnapshotOwner(r, "docker", "native")
	require.ErrorIs(t, err, sandbox.ErrSnapshotConflict)
	require.NoError(t, db.Migrator().DropTable(&database.Operation{}))
	_, err = SnapshotOwner(r, "docker", "native")
	require.ErrorContains(t, err, "no such table")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = SnapshotOwner(r.WithContext(ctx), "docker", "native")
	require.ErrorIs(t, err, context.Canceled)
}

type adoptionEngine struct {
	*engineFake
	request CreateSandboxRequest
	adopted database.Sandbox
	err     error
}

func (e *adoptionEngine) Create(ctx context.Context, req CreateSandboxRequest) (CreateSandboxResponse, error) {
	e.request = req
	return e.engineFake.Create(ctx, req)
}

func (e *adoptionEngine) AdoptCreation(_ context.Context, row database.Sandbox) error {
	e.adopted = row
	return e.err
}

func (e *adoptionEngine) CreationFailed(id string) { e.call("failed", id) }

func TestNativeAdoptionFailureRetainsExactCreationIdentity(t *testing.T) {
	a, engine, cache, r := newAdapterFixture(t)
	engine.createName = "public"
	native := &adoptionEngine{engineFake: engine, err: errors.New("unable to adopt")}
	a.engine = native
	ctx := t.Context()
	image, err := a.Materialize(ctx, sandbox.Image{RootDigest: "root", ManifestDigest: "manifest"})
	require.NoError(t, err)
	lease, err := a.Create(ctx, sandbox.RunOptions{Security: *testsupport.CompatiblePolicy(), ID: "public", Image: image, Warm: true, Timeout: 45 * time.Second,
		Resources: sandbox.ResourceLimits{CPUs: 0.5}})
	require.NoError(t, err)
	require.Equal(t, "public", native.request.PublicID)
	require.Equal(t, "root", native.request.ImageRoot)
	require.True(t, native.request.Warm)
	require.True(t, native.request.Ephemeral)
	require.Equal(t, 45*time.Second, native.request.TTL())
	require.Equal(t, ResourceLimits{Memory: 1024, CPUs: 0.5}, native.request.Limits())
	require.Equal(t, "public", lease.Sandbox().Name)
	provenance := image.Identity()
	provenance.BaseManifest, provenance.CacheVersion = "base", "v1"
	require.ErrorIs(t, lease.Adopt(ctx, provenance), native.err)
	require.Equal(t, "public", native.adopted.ID)
	require.Equal(t, engine.nativeID, native.adopted.NativeID)
	require.Equal(t, cache.ref, native.adopted.NativeImage)
	require.Equal(t, provenance.BaseManifest, native.adopted.BaseManifest)
	require.Equal(t, provenance.CacheVersion, native.adopted.CacheVersion)
	require.Equal(t, []engineCall{{"create", cache.ref}, {"failed", engine.nativeID}}, engine.calls)
	got, err := r.FindByID("public")
	require.NoError(t, err)
	require.Empty(t, got.ImageManifest)
}

func TestCreateRequestDefaults(t *testing.T) {
	var req CreateSandboxRequest
	require.Equal(t, 15*time.Minute, req.TTL())
	require.Equal(t, ResourceLimits{Memory: 1024, CPUs: 1}, req.Limits())
	req.Timeout = -1
	require.Equal(t, DefaultTTL, req.TTL())
}
