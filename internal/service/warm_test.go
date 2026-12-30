package service

import (
	"cmp"
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

// Exercise real adapter lookups and SQLite ownership with a hermetic native
// engine. Block a fill to force a simultaneous miss or target removal.
type warmEngine struct {
	*runtimeEngineFake
	kind           string
	gate           chan error
	entered        chan struct{}
	requestGate    chan struct{}
	requestEntered chan struct{}
}

func (e *warmEngine) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (runtimeio.CreateSandboxResponse, error) {
	if !req.Warm && e.requestGate != nil {
		select {
		case e.requestEntered <- struct{}{}:
		case <-ctx.Done():
			return runtimeio.CreateSandboxResponse{}, ctx.Err()
		}
		select {
		case <-e.requestGate:
		case <-ctx.Done():
			return runtimeio.CreateSandboxResponse{}, ctx.Err()
		}
	}
	if req.Warm && e.gate != nil {
		select {
		case e.entered <- struct{}{}:
		default:
		}
		select {
		case err := <-e.gate:
			if err != nil {
				return runtimeio.CreateSandboxResponse{}, err
			}
		case <-ctx.Done():
			return runtimeio.CreateSandboxResponse{}, ctx.Err()
		}
	}
	id := req.PublicID
	native := "native-" + id
	expires := time.Now().Add(req.TTL())
	op := database.Operation{ID: "fake:" + native, PublicID: id, NativeID: native, Token: native, Kind: "create", RuntimeKind: e.kind, PublicName: cmp.Or(req.Name, id), Deadline: &expires}
	if err := e.repo.BeginCreate(op, req.Mounts...); err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}
	err := e.repo.CommitCreation(op, database.Sandbox{ID: id, NativeID: native, RuntimeKind: e.kind, Name: op.PublicName, Tags: req.Tags,
		AttemptToken: native, Security: &req.Security, ImageRoot: req.ImageRoot, ImageRef: req.ImageRef, Ephemeral: req.Ephemeral, Warm: req.Warm, ExpiresAt: &expires})
	e.record("create", native)
	return runtimeio.CreateSandboxResponse{ID: native, Name: op.PublicName}, err
}

func (e *warmEngine) HandleWarm(ctx context.Context, id string, action runtimeio.WarmAction) error {
	repo := e.repo.WithContext(ctx)
	now := time.Now()
	row, err := action.Owner(repo, e.kind, id, now)
	if err != nil {
		return err
	}
	if action.Discard {
		return repo.DeleteSandbox(id)
	}
	if action.Claim {
		return action.Finish(repo, row, time.Now, func(string, time.Time, time.Duration) {})
	}
	return nil
}

type warmCache struct{ *cacheFake }

func (c warmCache) Materialize(_ context.Context, image sandbox.Image) (string, error) {
	return image.ManifestDigest, nil
}

const warmRef = "example.test/team/app:stable"

func warmFixture(t testing.TB, auto, block bool) (*Service, *warmEngine) {
	t.Helper()
	s, f, c, repo, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "fake", Security: sandbox.SecurityCapabilities{NetworkNone: true}})
	engine := &warmEngine{runtimeEngineFake: f, kind: s.caps.Runtime}
	if block {
		engine.gate = make(chan error)
		engine.entered = make(chan struct{}, 1)
	}
	adapter := runtimeio.New(engine, warmCache{c}, repo)
	s.Runtime, s.cache = adapter, adapter
	stop, err := s.startWarming(t.Context(), auto, func() bool { return false })
	require.NoError(t, err)
	t.Cleanup(stop)
	return s, engine
}

func TestWarmRemovalCancelsFillAndDoesNotWaitForMiss(t *testing.T) {
	s, engine := warmFixture(t, true, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	select {
	case <-engine.entered:
	case <-ctx.Done():
		t.Fatal("automatic fill did not start")
	}
	second, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	require.NoError(t, s.RemoveWarm(ctx, ""))
	require.Empty(t, s.ListWarm())
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 2)
}

func TestAutomaticWarmLearnsBurstsAndHonorsManualCapacity(t *testing.T) {
	for _, runtime := range []string{"docker", "container", "firecracker"} {
		t.Run(runtime, func(t *testing.T) {
			s, engine := warmFixture(t, true, true)
			s.caps.Runtime = runtime
			// This budget covers all six creates, two refills and seven
			// durable manual reservations, including under -race on Windows.
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			engine.requestGate = make(chan struct{})
			engine.requestEntered = make(chan struct{}, 6)
			engine.entered = make(chan struct{}, 6)
			done := make(chan error, 6)
			for range 6 {
				go func() {
					_, err := s.Create(ctx, createOptions(warmRef))
					done <- err
				}()
			}
			await := func(ch chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal("timed out waiting for native create")
				}
			}
			for range 6 {
				await(engine.requestEntered)
			}
			// Finish only one caller. Its automatic replenishment must wait
			// while other callers are still creating their sandboxes.
			engine.requestGate <- struct{}{}
			require.NoError(t, <-done)
			require.Len(t, s.ListWarm(), 1)
			select {
			case <-engine.entered:
				t.Fatal("background refill overtook foreground requests")
			case <-time.After(50 * time.Millisecond):
			}
			close(engine.requestGate)
			for range 5 {
				require.NoError(t, <-done)
			}
			await(engine.entered)
			await(engine.entered)
			require.Len(t, s.warm.fill, 2)
			close(engine.gate)
			want := 4
			if runtime != "docker" {
				want = 2
			}
			waitReady := func(n int) {
				t.Helper()
				require.Eventually(t, func() bool {
					for _, target := range s.ListWarm() {
						if target.Image == warmRef {
							return !target.Manual && target.Ready == n && target.Target == n
						}
					}
					return false
				}, 5*time.Second, 5*time.Millisecond)
			}
			waitReady(want)
			archive, platform := testsupport.OCIArchive(t)
			require.NoError(t, s.images.Import(ctx, archive, "fixed:local", platform))
			_, err := s.WarmWithSecurity(ctx, "fixed:local", 7, sandbox.SecurityOptions{})
			require.NoError(t, err)
			waitReady(1)
			require.NoError(t, s.RemoveWarm(ctx, "fixed:local"))
			waitReady(want)
			_, err = s.Create(ctx, createOptions(warmRef))
			require.NoError(t, err)
			waitReady(want - 1)
			require.NoError(t, s.RemoveWarm(ctx, ""))
			rows, err := s.repo.FindAll()
			require.NoError(t, err)
			require.Len(t, rows, 7)
		})
	}
}

func TestWarmConcurrentAcquisitionAndPrivateAccess(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	s.caps.Snapshots = true
	require.NoError(t, s.OpenSnapshots(ctx, t.TempDir(), 10<<30))
	_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		_, err := s.Inspect(ctx, sandbox.SandboxID(row.ID))
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, err = s.Route(ctx, row.Name)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		require.ErrorIs(t, s.WriteFile(ctx, sandbox.SandboxID(row.ID), "/tmp/file", "private"), sandbox.ErrNotFound)
		_, err = s.CreateSnapshot(ctx, sandbox.SandboxID(row.ID), "private")
		require.ErrorIs(t, err, sandbox.ErrNotFound)
	}
	for _, opts := range []sandbox.CreateOptions{
		{Image: warmRef, Security: sandbox.SecurityOptions{Network: "none"}},
		{Image: warmRef, Resources: sandbox.ResourceLimits{MemoryMB: 512}},
		{Image: warmRef, Ports: []sandbox.Port{{Number: 3000, Protocol: "tcp"}}},
		{Image: warmRef, Env: []string{"MODE=custom"}},
	} {
		_, err := s.Create(ctx, opts)
		require.NoError(t, err)
	}
	require.Equal(t, 2, s.ListWarm()[0].Ready)
	var wg sync.WaitGroup
	ids := make(chan sandbox.SandboxID, 8)
	for range cap(ids) {
		wg.Go(func() {
			item, err := s.Create(ctx, createOptions(warmRef))
			if err != nil {
				t.Errorf("create: %v", err)
			}
			ids <- item.ID
		})
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		require.False(t, seen[string(id)])
		seen[string(id)] = true
	}
	require.True(t, seen[rows[0].ID] && seen[rows[1].ID])
	require.NoError(t, s.RemoveWarm(ctx, ""))
	metrics, err := s.ImageMetrics(ctx)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.EqualValues(t, 12, metrics[0].Creations)
	require.EqualValues(t, 8, metrics[0].WarmHits+metrics[0].WarmMisses)
	require.GreaterOrEqual(t, metrics[0].WarmHits, int64(2))
	for id := range seen {
		row, err := s.repo.FindByID(id)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.False(t, row.Ephemeral || row.Warm)
	}
}

func TestSurplusReservesPrioritizeMeasuredSavings(t *testing.T) {
	older := &warmTarget{desired: 3}
	recent := &warmTarget{desired: 3, lastUsed: time.Now()}
	manual := &warmTarget{manual: true, count: 4}
	p := &warmManager{targets: map[string]*warmTarget{"old": older, "recent": recent, "manual": manual}}
	for range 2 {
		older.cold.observe(100 * time.Millisecond)
		older.warm.observe(10 * time.Millisecond)
	}
	p.rebalanceLocked()
	require.Equal(t, 3, recent.count)
	require.Equal(t, 1, older.count)
	older.cold.observe(100 * time.Millisecond)
	older.warm.observe(10 * time.Millisecond)
	p.rebalanceLocked()
	require.Equal(t, 3, older.count)
	require.Equal(t, 1, recent.count)
	require.Equal(t, 4, manual.count)
}

func TestWarmDockerVolumeDoesNotCreateSpeculativeStorage(t *testing.T) {
	s, engine, cache, _, store, platform, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "docker"})
	archive, _ := testsupport.OCIArchivePlatform(t, platform, "/data")
	require.NoError(t, store.Import(t.Context(), archive, warmRef, platform))
	stop, err := s.StartWarming(t.Context(), true)
	require.NoError(t, err)
	t.Cleanup(stop)
	_, err = s.WarmWithSecurity(t.Context(), warmRef, 1, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.Zero(t, cache.materializations)
	require.Empty(t, engine.calls)
	_, err = s.Create(t.Context(), createOptions(warmRef))
	require.NoError(t, err)
	require.Empty(t, s.ListWarm())
	_, entries, err := s.WarmHistory(t.Context(), "ls")
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRetagCannotConsumeOldReserve(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	old, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, old, 1)
	archive, platform := testsupport.OCIArchive(t)
	require.NoError(t, s.images.Import(ctx, archive, warmRef, platform))
	item, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	require.NotEqual(t, old[0].ID, string(item.ID))
	require.Empty(t, s.ListWarm())
}

func TestWarmCancellationAbandonsUnconfirmedTarget(t *testing.T) {
	s, engine := warmFixture(t, false, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
		result <- err
	}()
	select {
	case <-engine.entered:
		cancel()
	case <-ctx.Done():
		t.Fatal("manual fill did not start")
	}
	require.ErrorIs(t, <-result, context.Canceled)
	require.Empty(t, s.ListWarm())
	close(engine.gate)
	_, err := s.WarmWithSecurity(t.Context(), warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	require.NoError(t, s.RemoveWarm(t.Context(), warmRef))
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestWarmPartialBatchFailureDiscardsSuccessfulSibling(t *testing.T) {
	s, engine := warmFixture(t, false, true)
	engine.gate = make(chan error, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
		result <- err
	}()
	select {
	case <-engine.entered:
	case <-ctx.Done():
		t.Fatal("manual fill did not start")
	}
	s.warm.mu.Lock()
	done := s.warm.targets[warmRef].done
	s.warm.mu.Unlock()
	engine.gate <- nil
	engine.gate <- sandbox.ErrUnsupported
	require.ErrorIs(t, <-result, sandbox.ErrUnsupported)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("failed batch did not drain")
	}
	require.Empty(t, s.ListWarm())
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestWarmExpiredSlotFallsBackAndReplenishes(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	past := time.Now().Add(-time.Minute)
	rows[0].ExpiresAt = &past
	require.NoError(t, s.repo.Save(rows[0]))
	created, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	require.NotEqual(t, rows[0].ID, string(created.ID))
	require.Eventually(t, func() bool {
		targets := s.ListWarm()
		return len(targets) == 1 && targets[0].Ready == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, s.RemoveWarm(ctx, ""))
	remaining, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, string(created.ID), remaining[0].ID)
	history, err := s.repo.LoadWarmHistory("fake")
	require.NoError(t, err)
	require.Empty(t, history.Recent)
}

func TestWarmAutomaticEvictionAndManualPriority(t *testing.T) {
	s, _ := warmFixture(t, true, false)
	ctx := t.Context()
	archive, platform := testsupport.OCIArchive(t)
	for _, ref := range []string{"one:local", "two:local", "three:local", "four:local"} {
		require.NoError(t, s.images.Import(ctx, archive, ref, platform))
		_, err := s.Create(ctx, createOptions(ref))
		require.NoError(t, err)
	}
	require.Len(t, s.ListWarm(), 3)
	history, err := s.repo.LoadWarmHistory("fake")
	require.NoError(t, err)
	require.Len(t, history.Recent, 3)
	require.Equal(t, "four:local", history.Recent[0].Image.Ref)
	require.Equal(t, "two:local", history.Recent[2].Image.Ref)
	_, err = s.WarmWithSecurity(ctx, warmRef, 7, sandbox.SecurityOptions{})
	require.NoError(t, err)
	_, err = s.WarmWithSecurity(ctx, "one:local", 2, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	targets := s.ListWarm()
	require.Len(t, targets, 2)
	require.Equal(t, "four:local", targets[1].Image)
	s.warm.setPressure(true)
	targets = s.ListWarm()
	require.True(t, targets[1].Paused)
	require.False(t, targets[0].Paused)
	require.Equal(t, 7, targets[0].Ready)
	target, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, target.Ready)
	require.NoError(t, s.RemoveWarm(ctx, ""))
}

func TestPressureReclaimsOnlyIdleAutomaticGuestsAndResumes(t *testing.T) {
	s, _ := warmFixture(t, true, false)
	ctx := t.Context()
	first, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	waitForRows := func(count int) {
		t.Helper()
		require.Eventually(t, func() bool {
			rows, err := s.repo.FindAll()
			return err == nil && len(rows) == count && s.ListWarm()[0].Ready == count-1
		}, 5*time.Second, 10*time.Millisecond)
	}
	waitForRows(2)
	s.warm.setPressure(true)
	waitForRows(1)
	row, err := s.repo.FindByID(string(first.ID))
	require.NoError(t, err)
	require.NotNil(t, row)
	require.True(t, s.ListWarm()[0].Paused)
	s.warm.setPressure(false)
	waitForRows(2)
	require.NoError(t, s.RemoveWarm(ctx, ""))
}

func TestPressureRecoveryRequiresStableReadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &warmManager{ctx: ctx}
		start := time.Now()
		go p.watchPressure(func() bool {
			elapsed := time.Since(start)
			return elapsed == 5*time.Second || elapsed == 35*time.Second
		})
		synctest.Wait()
		pausedAfter := func(d time.Duration) bool {
			time.Sleep(d)
			synctest.Wait()
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.paused
		}
		require.True(t, pausedAfter(5*time.Second))
		require.True(t, pausedAfter(60*time.Second))
		require.False(t, pausedAfter(5*time.Second))
	})
}

func TestPressureInterruptsFillWithoutForgettingTarget(t *testing.T) {
	s, engine := warmFixture(t, true, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	select {
	case <-engine.entered:
	case <-ctx.Done():
		t.Fatal("fill did not start")
	}
	s.warm.setPressure(true)
	require.Eventually(t, func() bool {
		s.warm.mu.Lock()
		defer s.warm.mu.Unlock()
		g := s.warm.targets[warmRef]
		return g != nil && g.cancelFill == nil && len(g.ready) == 0
	}, time.Second, time.Millisecond)
	close(engine.gate)
	s.warm.setPressure(false)
	require.Eventually(t, func() bool { return s.ListWarm()[0].Ready == 1 }, time.Second, time.Millisecond)
	require.NoError(t, s.RemoveWarm(ctx, ""))
}

func TestVMWarmKeepsLastSizeAndOneAutomaticImage(t *testing.T) {
	for _, runtime := range []string{"container", "firecracker"} {
		t.Run(runtime, func(t *testing.T) { testVMWarm(t, runtime) })
	}
}

func testVMWarm(t *testing.T, runtime string) {
	s, engine := warmFixture(t, false, false)
	s.warm.stop()
	s.caps.Runtime, engine.kind = runtime, runtime
	ctx := t.Context()
	start := func() {
		stop, err := s.startWarming(ctx, true, func() bool { return false })
		require.NoError(t, err)
		t.Cleanup(stop)
	}
	start()
	archive, platform := testsupport.OCIArchive(t)
	require.NoError(t, s.images.Import(ctx, archive, "one:local", platform))
	_, err := s.Create(ctx, createOptions("one:local"))
	require.NoError(t, err)
	opts := sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{CPUs: 2, MemoryMB: 768}}
	_, err = s.Create(ctx, opts)
	require.NoError(t, err)
	ready := func() sandbox.SandboxID {
		t.Helper()
		var id sandbox.SandboxID
		require.Eventually(t, func() bool {
			s.warm.mu.Lock()
			defer s.warm.mu.Unlock()
			g := s.warm.targets[warmRef]
			if len(s.warm.targets) != 1 || g == nil || g.key.Resources != opts.Resources || len(g.ready) == 0 {
				return false
			}
			id = g.ready[0].ID
			return true
		}, 5*time.Second, 10*time.Millisecond)
		return id
	}
	ready()
	require.NoError(t, s.RemoveWarm(ctx, ""))
	s.warm.stop()
	start()
	restored := ready()
	claim, err := s.Create(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, restored, claim.ID)
	_, err = s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
	require.NoError(t, err)
	old := ready()
	opts.Resources = sandbox.ResourceLimits{CPUs: 1, MemoryMB: 512}
	miss, err := s.Create(ctx, opts)
	require.NoError(t, err)
	require.NotEqual(t, old, miss.ID)
	require.NotEqual(t, old, ready())
	require.True(t, s.ListWarm()[0].Manual)
	require.Equal(t, 2, s.ListWarm()[0].Target)
	require.NoError(t, s.RemoveWarm(ctx, ""))
}
