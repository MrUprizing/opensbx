//go:build linux

package firecracker

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"
)

// A separate inventory survives simulated daemon crashes. Recording the token
// here, not in the fixture database, catches mutations against foreign jails.
type testMachine struct {
	dir                                string
	db                                 *sql.DB
	mu                                 sync.Mutex
	tokens, states                     map[string]string
	starts                             int
	startError, bootError, removeError error
}

func (v *testMachine) jail(id string) string                     { return filepath.Join(v.dir, "instances", id) }
func (v *testMachine) check(ctx context.Context) (string, error) { return "fixture", ctx.Err() }

func (v *testMachine) start(_ context.Context, m *instance, _ *os.File, _ bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.starts++
	if v.startError != nil {
		return v.startError
	}
	id := m.Request.ID
	if v.tokens[id] != "" {
		return errors.New("two VMMs for one disk")
	}
	v.tokens[id], v.states[id] = m.Request.Token, "running"
	m.Ports = map[string]string{}
	for _, p := range m.Request.Ports {
		m.Ports[p] = "49152"
	}
	return nil
}
func (v *testMachine) configure(_ context.Context, _ *instance, _ *os.File) error {
	return v.bootError
}
func (v *testMachine) state(_ context.Context, id, token string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.tokens[id] == "" {
		return "stopped", nil
	}
	if v.tokens[id] != token {
		return "", errors.New("foreign VMM")
	}
	return v.states[id], nil
}
func (v *testMachine) patch(_ context.Context, id, target string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch target {
	case "Paused":
		v.states[id] = "paused"
	case "Resumed":
		v.states[id] = "running"
	default:
		return errors.New("bad state")
	}
	return nil
}
func (v *testMachine) remove(_ context.Context, id, token string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.removeError != nil {
		return v.removeError
	}
	if owner := v.tokens[id]; owner != "" && owner != token {
		return errors.New("foreign VMM")
	}
	delete(v.tokens, id)
	return nil
}

func testClient(t *testing.T) (*Client, *testMachine) {
	t.Helper()
	// Unix sockets must fit in sockaddr_un even for long subtest names.
	dir, err := os.MkdirTemp("", "fc")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	require.NoError(t, os.Mkdir(filepath.Join(dir, "instances"), 0700))
	db, err := database.Open(filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	v := &testMachine{dir: dir, db: sql, tokens: map[string]string{}, states: map[string]string{}}
	c := newClient(database.NewRepository(db), dir, v, func(_ context.Context, _, _, disk string, prepare func(*os.File) error) (rootfs.Disk, error) {
		if err := os.WriteFile(disk, []byte("private disk"), 0600); err != nil {
			return rootfs.Disk{}, err
		}
		d, err := testDisk(disk, prepare)
		d.Config = v1.Config{WorkingDir: "/work", User: "1000"}
		return d, err
	})
	t.Cleanup(func() { c.Shutdown(context.Background()) })
	return c, v
}

func testDisk(path string, prepare func(*os.File) error) (rootfs.Disk, error) {
	f, err := os.Open(path)
	if err != nil {
		return rootfs.Disk{}, err
	}
	if err := prepare(f); err != nil {
		f.Close()
		return rootfs.Disk{}, err
	}
	return rootfs.Disk{File: f}, nil
}

func testRequest() runtimeio.CreateSandboxRequest {
	return runtimeio.CreateSandboxRequest{
		PublicID: "sbx-" + randomID(), Image: "image-ref", ImageRoot: "root",
		Security: sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"},
		Ports:    []string{"80/tcp"},
	}
}

func createTestSandbox(t *testing.T, c *Client, req runtimeio.CreateSandboxRequest) runtimeio.CreateSandboxResponse {
	t.Helper()
	return createWithPolicy(t, c, req, sandbox.SnapshotPolicy{})
}

func createCaptureSandbox(t *testing.T, c *Client) string {
	t.Helper()
	return createWithPolicy(t, c, testRequest(), sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}).ID
}

func createWithPolicy(t *testing.T, c *Client, req runtimeio.CreateSandboxRequest, policy sandbox.SnapshotPolicy) runtimeio.CreateSandboxResponse {
	t.Helper()
	ctx := t.Context()
	created, err := c.Create(ctx, req)
	require.NoError(t, err)
	row, err := c.owned(created.ID)
	require.NoError(t, err)
	require.Equal(t, req.PublicID, row.ID)
	require.Equal(t, req.ImageRoot, row.ImageRoot)
	row.ImageManifest = "manifest"
	row.SnapshotPolicy = policy
	require.NoError(t, c.AdoptCreation(ctx, *row))
	return created
}

func TestMachineRequiresImageRootBeforeBoot(t *testing.T) {
	req := testRequest()
	req.ImageRoot = ""
	_, err := new(Client).Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}

func TestNamedMachineReservesPublicIdentityBeforeBoot(t *testing.T) {
	c, v := testClient(t)
	req := testRequest()
	req.Name, req.Tags = "frontend", map[string]string{"project": "demo"}
	req.PublicID = "sbx-one"
	created := createTestSandbox(t, c, req)
	require.NotEqual(t, req.Name, created.ID)
	require.Equal(t, req.Name, created.Name)
	req.PublicID = "sbx-two"
	_, err := c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.Equal(t, 1, v.starts)
	row, err := c.repo.PublicView().NamedOwner(kind, req.Name)
	require.NoError(t, err)
	require.Equal(t, "sbx-one", row.ID)
	require.Equal(t, req.Tags, row.Tags)
	require.NoError(t, c.Remove(t.Context(), created.ID))
}

func TestPersistentLifecycleAndRouting(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	req := testRequest()
	req.PublicID = "sbx-demo"
	id := createTestSandbox(t, c, req).ID
	list, err := c.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, id, list[0].ID)
	require.Equal(t, "sbx-demo", list[0].Name)
	network, err := c.GetNetwork(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "49152", network.PortsMap[network.MainPort])
	_, err = c.Start(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrAlreadyRunning)
	_, err = c.ExportRootFS(ctx, id, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrSnapshotConflict)
	require.NoError(t, c.Pause(ctx, id))
	require.ErrorIs(t, c.Pause(ctx, id), sandbox.ErrAlreadyPaused)
	route, err := c.Routing(ctx, id)
	require.NoError(t, err)
	require.False(t, route.Running)
	_, err = c.guestSocket(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.NoError(t, c.Resume(ctx, id))
	require.ErrorIs(t, c.Resume(ctx, id), sandbox.ErrNotPaused)
	_, err = c.guestSocket(ctx, id)
	require.NoError(t, err)
	require.NoError(t, c.RenewExpiration(ctx, id, 300))
	d, err := c.Inspect(ctx, id)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(300*time.Second), *d.ExpiresAt, 2*time.Second)
	require.NoError(t, c.Stop(ctx, id))
	require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrAlreadyStopped)
	require.ErrorIs(t, c.Pause(ctx, id), sandbox.ErrNotRunning)
	d, err = c.Inspect(ctx, id)
	require.NoError(t, err)
	require.False(t, d.Running)
	require.Nil(t, d.ExpiresAt)
	require.NotEmpty(t, d.FinishedAt)
	_, err = c.Start(ctx, id)
	require.NoError(t, err)
	_, err = c.Restart(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 3, v.starts)
	require.NoError(t, c.Remove(ctx, id))
	require.NoDirExists(t, c.path(id))
	require.ErrorIs(t, c.Remove(ctx, id), sandbox.ErrNotFound)
	ops, err := c.repo.Operations(kind)
	require.NoError(t, err)
	require.Empty(t, ops)
}

func requireCapture(t *testing.T, c *Client, id, trigger string) {
	t.Helper()
	row, err := c.owned(id)
	require.NoError(t, err)
	require.Equal(t, trigger, row.SnapshotTrigger)
	if trigger == "" {
		require.Empty(t, row.SnapshotStatus)
		return
	}
	require.Equal(t, "pending", row.SnapshotStatus)
	require.Nil(t, row.ExpiresAt)
}

func TestCaptureRequiresEffectiveStop(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createCaptureSandbox(t, c)
	_, err := c.Restart(ctx, id)
	require.NoError(t, err)
	requireCapture(t, c, id, "")
	require.NoError(t, c.Stop(ctx, id))
	requireCapture(t, c, id, "stop")
	require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrSnapshotConflict)

	paused := createCaptureSandbox(t, c)
	require.NoError(t, c.Pause(ctx, paused))
	require.NoError(t, c.Stop(ctx, paused))
	requireCapture(t, c, paused, "stop")

	stopped := createCaptureSandbox(t, c)
	delete(v.tokens, stopped)
	require.ErrorIs(t, c.Stop(ctx, stopped), sandbox.ErrAlreadyStopped)
	requireCapture(t, c, stopped, "")

	missing := createCaptureSandbox(t, c)
	require.NoError(t, os.Remove(c.disk(missing)))
	require.NoError(t, c.Stop(ctx, missing))
	requireCapture(t, c, missing, "")
}

func TestCaptureStopEvidenceSurvivesCommitFailure(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createCaptureSandbox(t, c)
	allow := blockWrites(t, v, "DELETE ON operations")
	require.ErrorContains(t, c.Stop(ctx, id), "write blocked")
	allow()
	require.NotContains(t, v.tokens, id)
	requireCapture(t, c, id, "")
	op, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.True(t, op.StopObserved)
	require.NoError(t, c.recovery.Run(ctx, op.ID))
	requireCapture(t, c, id, "stop")
}

func TestCaptureRecoveryChecksOwnerAndPersistsEvidenceBeforeRemoval(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createCaptureSandbox(t, c)
	op, err := c.repo.BeginStop(kind, id, "ttl")
	require.NoError(t, err)
	v.tokens[id] = randomID()
	require.True(t, runtimeio.IsDeferredRecovery(c.reconcile(ctx, *op)))
	v.tokens[id] = op.Token
	allow := blockWrites(t, v, "UPDATE OF stop_observed ON operations")
	require.ErrorContains(t, c.reconcile(ctx, *op), "write blocked")
	allow()
	require.Equal(t, op.Token, v.tokens[id])
	requireCapture(t, c, id, "")
	require.NoError(t, c.Recover(ctx))
	requireCapture(t, c, id, "ttl")
}

func TestShutdownPreservesExistingCaptureTriggersOnly(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	fresh := createCaptureSandbox(t, c)
	interrupted := createCaptureSandbox(t, c)
	_, err := c.repo.BeginStop(kind, interrupted, "stop")
	require.NoError(t, err)
	expired := createCaptureSandbox(t, c)
	deadline := time.Now().Add(-time.Minute)
	require.NoError(t, c.repo.SetDeadline(expired, kind, &deadline))
	require.NoError(t, c.expire(ctx, expired, deadline))
	requireCapture(t, c, expired, "ttl")
	c.Shutdown(ctx)
	require.Empty(t, v.tokens)
	requireCapture(t, c, fresh, "")
	requireCapture(t, c, interrupted, "stop")
	requireCapture(t, c, expired, "ttl")
}

func TestFailedBootRetainsExactCompensation(t *testing.T) {
	c, v := testClient(t)
	v.bootError = errors.New("agent unavailable")
	v.removeError = errors.New("host unavailable")
	ctx := t.Context()
	_, err := c.Create(ctx, testRequest())
	require.ErrorIs(t, err, v.bootError)
	require.ErrorIs(t, err, v.removeError)
	ops, err := c.repo.Operations(kind)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	op := ops[0]
	v.removeError = nil
	v.tokens[op.NativeID] = "other"
	require.ErrorContains(t, c.recovery.Run(ctx, op.ID), "foreign VMM")
	require.DirExists(t, c.path(op.NativeID))
	v.tokens[op.NativeID] = op.Token
	require.NoError(t, c.recovery.Run(ctx, op.ID))
	require.NoDirExists(t, c.path(op.NativeID))
	require.Empty(t, v.tokens)
}

func TestRecoveryDoesNotReplayInterruptedRestart(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createCaptureSandbox(t, c)
	until := time.Now().Add(time.Hour)
	op, err := c.repo.BeginOperation(kind, id, "restart", &until)
	require.NoError(t, err)
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	m.BootOperation = op.ID
	require.NoError(t, c.save(m))
	require.NoError(t, c.Recover(ctx))
	d, err := c.Inspect(ctx, id)
	require.NoError(t, err)
	require.True(t, d.Running)
	require.True(t, d.ExpiresAt.Equal(until))
	_, err = c.repo.BeginOperation(kind, id, "restart", &until)
	require.NoError(t, err)
	require.NoError(t, c.Recover(ctx))
	d, err = c.Inspect(ctx, id)
	require.NoError(t, err)
	require.False(t, d.Running)
	require.Equal(t, 1, v.starts)
	requireCapture(t, c, id, "")

	v.bootError = errors.New("guest setup failed")
	_, err = c.Start(ctx, id)
	require.ErrorIs(t, err, v.bootError)
	require.NoError(t, c.Recover(ctx))
	require.NotContains(t, v.tokens, id)
	requireCapture(t, c, id, "")
}

func TestRecoveryRevokesDiskAccessBeforeReleasingJail(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	disk := c.disk(id)
	require.NoError(t, os.Chmod(disk, 0660))
	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	v.removeError = errors.New("helper unavailable")
	require.ErrorIs(t, c.reconcile(ctx, *op), v.removeError)
	require.Contains(t, v.tokens, id)
	info, err := os.Stat(disk)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	v.removeError = nil
	require.NoError(t, c.Recover(ctx))
	require.NotContains(t, v.tokens, id)
	require.FileExists(t, disk)
}

func TestRecoveryRetainsOperationWhenReaderDiskCannotBeRevoked(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	parent := volumeFixture(t, c, 1)
	version := database.Volume{
		ID: "vol-" + randomID(), Token: randomID(), Runtime: kind,
		ParentID: parent.ID, Name: "snapshot",
	}
	require.NoError(t, c.repo.ReserveVolume(&version))
	parentRef := parent.Ref()
	capacity, err := c.CreateVolumeData(ctx, version.Ref(), &parentRef)
	require.NoError(t, err)
	version.CapacityMiB = capacity
	require.NoError(t, c.repo.PublishVolume(version))

	req := testRequest()
	req.Mounts = []sandbox.ResolvedMount{{
		Mount: sandbox.Mount{Volume: parent.Name, Version: version.Name, Destination: "/cache", ReadOnly: true},
		Ref:   version.Ref(),
	}}
	id := createTestSandbox(t, c, req).ID
	reader := c.readerDisk(id, version.Ref())
	require.FileExists(t, reader)

	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	backup := reader + ".backup"
	require.NoError(t, os.Rename(reader, backup))
	require.NoError(t, os.Symlink(backup, reader))
	err = c.reconcile(ctx, *op)
	require.Error(t, err)
	require.True(t, runtimeio.IsDeferredRecovery(err))
	require.Contains(t, machine.tokens, id, "the VMM must retain ownership until disk access is revoked")
	pending, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, pending)

	require.NoError(t, os.Remove(reader))
	require.NoError(t, os.Rename(backup, reader))
	require.NoError(t, c.Recover(ctx))
	require.NotContains(t, machine.tokens, id)
	require.NoFileExists(t, reader)
}

func TestRecoveryRetainsOperationWhenSandboxMetadataIsUnreadable(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	metadata := filepath.Join(c.path(id), "metadata.json")
	require.NoError(t, os.WriteFile(metadata, []byte("{"), 0600))

	err = c.reconcile(ctx, *op)
	require.ErrorContains(t, err, "unexpected end")
	require.Contains(t, machine.tokens, id)
	pending, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, pending)
}

func TestRecoveryExpiresPersistentAndDeletesEphemeral(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	persistent := createCaptureSandbox(t, c)
	expired := time.Now().Add(-time.Minute)
	require.NoError(t, c.repo.SetDeadline(persistent, kind, &expired))
	req := testRequest()
	req.Ephemeral = true
	run := createTestSandbox(t, c, req)
	require.NoError(t, c.Recover(ctx))
	require.NoDirExists(t, c.path(run.ID))
	d, err := c.Inspect(ctx, persistent)
	require.NoError(t, err)
	require.False(t, d.Running)
	requireCapture(t, c, persistent, "ttl")
}

func TestWarmClaimIsPrivateExactSizeAndSingleUse(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	req := testRequest()
	req.PublicID = "public"
	req.Warm, req.Ephemeral, req.Ports = true, true, nil
	id := createTestSandbox(t, c, req).ID
	items, err := c.List(ctx)
	require.NoError(t, err)
	require.Empty(t, items)
	action := runtimeio.WarmAction{ID: "public", Claim: true, TTL: time.Minute, Image: sandbox.WarmImage{
		Root: "root", Manifest: "manifest", Policy: req.Security, Resources: sandbox.ResourceLimits{}.WithDefaults()}}
	require.ErrorIs(t, c.HandleWarm(ctx, id, action), sandbox.ErrNotRunning)
	check := action
	check.Claim = false
	// An unavailable telemetry endpoint must not reject a verified reserve.
	require.NoError(t, c.HandleWarm(ctx, id, check))
	action.Resources = action.Image.Resources
	require.NoError(t, c.HandleWarm(ctx, id, action))
	require.ErrorIs(t, c.HandleWarm(ctx, id, action), sandbox.ErrNotFound)
	items, err = c.List(ctx)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.WithinDuration(t, time.Now().Add(time.Minute), *items[0].ExpiresAt, time.Second)
}

func TestLiveExpirationAndRenewal(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	req := testRequest()
	req.Timeout = 1
	renewed := createTestSandbox(t, c, req)
	require.NoError(t, c.RenewExpiration(ctx, renewed.ID, 300))
	req.PublicID = "sbx-persistent"
	persistent := createTestSandbox(t, c, req)
	req.PublicID = "sbx-run"
	req.Ephemeral = true
	run := createTestSandbox(t, c, req)
	require.Eventually(t, func() bool {
		d, err := c.Inspect(ctx, persistent.ID)
		_, runErr := c.Inspect(ctx, run.ID)
		return err == nil && !d.Running && d.ExpiresAt == nil && errors.Is(runErr, sandbox.ErrNotFound)
	}, 5*time.Second, 25*time.Millisecond)
	require.ErrorIs(t, c.RenewExpiration(ctx, persistent.ID, 60), sandbox.ErrNotRunning)
	d, err := c.Inspect(ctx, renewed.ID)
	require.NoError(t, err)
	require.True(t, d.Running)
	require.NoDirExists(t, c.path(run.ID))
}
