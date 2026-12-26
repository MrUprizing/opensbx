package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

type ensureResult struct {
	item sandbox.Created
	err  error
}

func TestEnsureComparesCanonicalEgress(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	s.caps.Security.NetworkAllowlist = true
	opts := sandbox.CreateOptions{Name: "dependencies", Image: warmRef, Security: sandbox.SecurityOptions{
		Network: "allowlist", Rules: sandbox.NetworkRules{AllowDomains: []string{"B.example.", "a.example", "a.example"}, DenyCIDRs: []string{"8.8.8.0/24"}},
	}}
	first, err := s.Ensure(t.Context(), opts, false)
	require.NoError(t, err)
	opts.Security.Rules.AllowDomains = []string{"a.example", "b.example"}
	second, err := s.Ensure(t.Context(), opts, false)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, "reused", second.Action)
	opts.Security.Rules.DenyCIDRs = nil
	_, err = s.Ensure(t.Context(), opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
}

func concurrentRequests(n int, run func(i int) (sandbox.Created, error)) []ensureResult {
	results := make([]ensureResult, n)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-gate
			results[i].item, results[i].err = run(i)
		})
	}
	close(gate)
	wg.Wait()
	return results
}

func TestEnsureConcurrentCreation(t *testing.T) {
	for _, mode := range []string{"ensure", "create", "mixed policies", "mixed images"} {
		t.Run(mode, func(t *testing.T) {
			s, engine := warmFixture(t, false, false)
			ctx := t.Context()
			const other = "example.test/team/app:other"
			if mode == "mixed images" {
				archive, platform := testsupport.OCIArchive(t)
				require.NoError(t, s.images.Import(ctx, archive, other, platform))
			}
			results := concurrentRequests(100, func(i int) (sandbox.Created, error) {
				opts := sandbox.CreateOptions{Name: "frontend", Image: warmRef}
				if mode == "create" {
					return s.Create(ctx, opts)
				}
				if i%2 == 1 {
					switch mode {
					case "mixed policies":
						opts.Security.Network = "none"
					case "mixed images":
						opts.Image = other
					}
				}
				return s.Ensure(ctx, opts, false)
			})
			owners, err := s.repo.FindAll()
			require.NoError(t, err)
			require.Len(t, owners, 1)
			owner := owners[0]
			created := 0
			for i, r := range results {
				if mode == "create" && r.item.Action != "created" ||
					mode == "mixed policies" && (owner.Security.Network == "none") != (i%2 == 1) ||
					mode == "mixed images" && (owner.ImageRef == other) != (i%2 == 1) {
					require.ErrorIs(t, r.err, sandbox.ErrConflict)
					require.Empty(t, r.item.ID)
					continue
				}
				require.NoError(t, r.err)
				require.Equal(t, owner.ID, string(r.item.ID))
				require.Equal(t, "frontend", r.item.Name)
				if r.item.Action == "created" {
					created++
				} else {
					require.Equal(t, "reused", r.item.Action)
				}
			}
			require.Equal(t, 1, created)
			var calls int
			for _, c := range engine.calls {
				if c.op == "create" {
					calls++
				}
			}
			require.Equal(t, 1, calls)
			require.Zero(t, s.names.References("frontend"))
			ops, err := s.repo.Operations("fake")
			require.NoError(t, err)
			require.Empty(t, ops)
		})
	}
}

func TestEnsureCanceledCreatorAndWaiterDoNotBlockOtherNames(t *testing.T) {
	s, engine := warmFixture(t, false, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	engine.requestGate = make(chan struct{})
	engine.requestEntered = make(chan struct{})
	request := func(ctx context.Context, name string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := s.Ensure(ctx, sandbox.CreateOptions{Name: name, Image: warmRef}, false)
			done <- err
		}()
		return done
	}
	waitForEntry := func() {
		t.Helper()
		select {
		case <-engine.requestEntered:
		case <-ctx.Done():
			t.Fatal("unrelated name or retry was blocked")
		}
	}
	leader, stopLeader := context.WithCancel(ctx)
	first := request(leader, "one")
	waitForEntry()
	waiter, stopWaiter := context.WithCancel(ctx)
	second := request(waiter, "one")
	retry := request(ctx, "one")
	other := request(ctx, "two")
	waitForEntry()
	require.Eventually(t, func() bool { return s.names.References("one") == 3 }, 5*time.Second, time.Millisecond)
	stopWaiter()
	require.ErrorIs(t, <-second, context.Canceled)
	stopLeader()
	require.ErrorIs(t, <-first, context.Canceled)
	waitForEntry()
	close(engine.requestGate)
	require.NoError(t, <-retry)
	require.NoError(t, <-other)
	require.Zero(t, s.names.References("one"))
	require.Zero(t, s.names.References("two"))
}

type ensureRuntime struct {
	sandbox.Runtime
	state     string
	starts    int
	startErr  error
	onInspect func()
	onStart   func()
}

func (r *ensureRuntime) Inspect(context.Context, sandbox.SandboxID) (sandbox.Detail, error) {
	if r.onInspect != nil {
		r.onInspect()
	}
	return sandbox.Detail{Summary: sandbox.Summary{State: r.state}}, nil
}

func (r *ensureRuntime) Start(context.Context, sandbox.SandboxID) (sandbox.Started, error) {
	if r.startErr != nil {
		return sandbox.Started{}, r.startErr
	}
	r.starts++
	if r.onStart != nil {
		r.onStart()
	}
	r.state = "running"
	return sandbox.Started{}, nil
}

func TestEnsureLifecycleAndOwnershipRechecks(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	opts := sandbox.CreateOptions{Name: "app", Image: warmRef, Tags: map[string]string{"env": "dev"}}
	first, err := s.Create(ctx, opts)
	require.NoError(t, err)
	before, err := s.repo.NamedOwner("fake", opts.Name)
	require.NoError(t, err)
	r := &ensureRuntime{Runtime: s.Runtime, state: "exited"}
	r.onStart = func() {
		op, err := s.repo.BeginOperation("fake", before.NativeID, "start", before.ExpiresAt)
		require.NoError(t, err)
		require.NoError(t, s.repo.CompleteOperation(*op, nil, before.ExpiresAt))
	}
	s.Runtime = r
	opts.Timeout, opts.Tags = time.Hour, map[string]string{"env": "changed"}
	stopped, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.State)
	require.Equal(t, first.Tags, stopped.Tags)
	require.Zero(t, r.starts)
	r.startErr = errors.New("boot failed")
	_, err = s.Ensure(ctx, opts, true)
	require.ErrorIs(t, err, r.startErr)
	r.startErr = nil
	results := concurrentRequests(100, func(int) (sandbox.Created, error) {
		return s.Ensure(ctx, opts, true)
	})
	starts := 0
	for _, result := range results {
		require.NoError(t, result.err)
		require.Equal(t, first.ID, result.item.ID)
		require.Equal(t, "running", result.item.State)
		if result.item.Action == "started" {
			starts++
		}
	}
	require.Equal(t, 1, starts)
	require.Equal(t, 1, r.starts)
	r.state = "paused"
	paused, err := s.Ensure(ctx, opts, true)
	require.NoError(t, err)
	require.Equal(t, "paused", paused.State)
	require.Equal(t, "reused", paused.Action)
	after, err := s.repo.NamedOwner("fake", opts.Name)
	require.NoError(t, err)
	require.Equal(t, before.ExpiresAt, after.ExpiresAt)
	r.state = "restarting"
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	r.state = "running"
	past := time.Now().Add(-time.Minute)
	require.NoError(t, s.repo.SetDeadline(after.NativeID, "fake", &past))
	_, err = s.Ensure(ctx, opts, true)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	r.onInspect = func() { require.NoError(t, s.repo.DeleteSandbox(after.ID)) }
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	r.onInspect = nil
	next, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, next.ID)
}

func TestEnsureFailsClosedWhenObservationFails(t *testing.T) {
	s, engine := warmFixture(t, false, false)
	ctx := t.Context()
	opts := sandbox.CreateOptions{Name: "app", Image: warmRef}
	first, err := s.Create(ctx, opts)
	require.NoError(t, err)

	engine.inspectErr = sandbox.ErrNotFound
	_, err = s.Ensure(ctx, opts, true)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	engine.inspectErr = nil

	r := &ensureRuntime{Runtime: s.Runtime, state: "running"}
	s.Runtime = r
	owner, err := s.repo.NamedOwner("fake", opts.Name)
	require.NoError(t, err)
	require.NotNil(t, owner)
	var pending *database.Operation
	r.onInspect = func() {
		var err error
		pending, err = s.repo.BeginOperation("fake", owner.NativeID, "stop", nil)
		require.NoError(t, err)
	}
	_, err = s.Ensure(ctx, opts, true)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.NoError(t, s.repo.ClearOperation(*pending))
	r.onInspect = func() {
		op, err := s.repo.BeginOperation("fake", owner.NativeID, "restart", owner.ExpiresAt)
		require.NoError(t, err)
		require.NoError(t, s.repo.CompleteOperation(*op, nil, owner.ExpiresAt))
	}
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	r.onInspect = nil
	reused, err := s.Ensure(ctx, opts, true)
	require.NoError(t, err)
	require.Equal(t, first.ID, reused.ID)
	require.Zero(t, r.starts)

	canceled, cancel := context.WithCancel(ctx)
	r.onInspect = cancel
	_, err = s.Inspect(canceled, first.ID)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEnsureValidatesEveryCallerAndRetaggedContent(t *testing.T) {
	s, engine := warmFixture(t, false, false)
	ctx := t.Context()
	for _, opts := range []sandbox.CreateOptions{{Image: warmRef}, {Image: warmRef, Name: "invalid."}, {Image: warmRef, Name: "ok", Tags: map[string]string{"": "v"}}} {
		_, err := s.Ensure(ctx, opts, false)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	opts := sandbox.CreateOptions{Name: "app", Image: warmRef}
	_, err := s.Run(ctx, opts, sandbox.ProcessRequest{}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.Empty(t, engine.calls)
	first, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	opts.Security = sandbox.SecurityOptions{Profile: "compatible", Network: "default"}
	same, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, first.ID, same.ID)
	require.NoError(t, s.images.Remove(ctx, warmRef, false))
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrImageNotFound)
	archive, platform := testsupport.OCIArchive(t)
	require.NoError(t, s.images.Import(ctx, archive, warmRef, platform))
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.Len(t, engine.calls, 2)
}

func TestEnsureWarmTagsAndRecovery(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	opts := sandbox.CreateOptions{Name: "front", Image: warmRef, Tags: map[string]string{"project": "app"}}
	item, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, rows[0].ID, string(item.ID))
	require.Equal(t, opts.Name, item.Name)
	detail, err := s.Inspect(ctx, item.ID)
	require.NoError(t, err)
	require.Equal(t, opts.Tags, detail.Tags)
	require.ErrorIs(t, s.SetTags(ctx, item.ID, nil), sandbox.ErrInvalidInput)
	require.ErrorIs(t, s.SetTags(ctx, item.ID, map[string]string{"bad key": "v"}), sandbox.ErrInvalidInput)
	require.NoError(t, s.SetTags(ctx, item.ID, map[string]string{"env": "test"}))
	found, err := s.ListFiltered(ctx, opts.Tags)
	require.NoError(t, err)
	require.Empty(t, found)
	_, err = s.ListFiltered(ctx, map[string]string{"": "bad"})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	same, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, item.ID, same.ID)
	require.Equal(t, map[string]string{"env": "test"}, same.Tags)
	op, err := s.repo.BeginOperation("fake", rows[0].NativeID, "delete", nil)
	require.NoError(t, err)
	_, err = s.Ensure(ctx, opts, true)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.NoError(t, s.repo.DeleteOperation(*op))
}

func TestEnsurePendingCreationPreventsDuplicateAfterInterruption(t *testing.T) {
	s, engine := warmFixture(t, false, false)
	op := database.Operation{ID: "fake:lost", Token: "lost", PublicID: "sbx-lost", RuntimeKind: "fake", PublicName: "frontend", Kind: "create"}
	require.NoError(t, s.repo.BeginCreate(op))
	opts := sandbox.CreateOptions{Name: op.PublicName, Image: warmRef}
	_, err := s.Ensure(t.Context(), opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.Empty(t, engine.calls)
	require.NoError(t, s.repo.DeleteOperation(op))
	item, err := s.Ensure(t.Context(), opts, false)
	require.NoError(t, err)
	require.Equal(t, "created", item.Action)
}

func BenchmarkEnsureExisting(b *testing.B) {
	s, _ := warmFixture(b, false, false)
	opts := sandbox.CreateOptions{Name: "bench", Image: warmRef}
	first, err := s.Create(b.Context(), opts)
	require.NoError(b, err)
	s.Runtime = &ensureRuntime{Runtime: s.Runtime, state: "running"}
	b.ReportAllocs()
	for b.Loop() {
		got, err := s.Ensure(b.Context(), opts, false)
		if err != nil || got.ID != first.ID {
			b.Fatal(fmt.Errorf("unexpected reuse: %+v, %v", got, err))
		}
	}
}
