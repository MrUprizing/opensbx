package runtimeio

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestCacheLocksRejectsPrecanceledContextWithoutRegisteringReference(t *testing.T) {
	var locks KeyLocks
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, err := locks.Acquire(ctx, "cache:precanceled")
	if release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("precanceled acquire returned release=%t err=%v; want nil and context.Canceled", release != nil, err)
	}
	assertCacheLockEntries(t, &locks, 0)
}

type cancelOnRegistration struct {
	context.Context
	cancel context.CancelFunc
	locks  *KeyLocks
}

func (c cancelOnRegistration) Err() error {
	if c.locks.References("cache:registered") > 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestCacheLocksCancellationAfterRegistrationReleasesOwnership(t *testing.T) {
	var locks KeyLocks
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// With the key initially free, cancel at the first cancellation check
	// after registration, before ownership can be returned to the caller.
	release, err := locks.Acquire(cancelOnRegistration{ctx, cancel, &locks}, "cache:registered")
	if release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition returned release=%t err=%v", release != nil, err)
	}
	assertCacheLockEntries(t, &locks, 0)
}

func TestCacheLocksDeadlineWhileWaitingReturnsOriginalContextError(t *testing.T) {
	var locks KeyLocks
	ownerRelease, err := locks.Acquire(context.Background(), "cache:deadline")
	if err != nil {
		t.Fatal(err)
	}
	ownerReleased := false
	defer func() {
		if !ownerReleased {
			ownerRelease()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	type result struct {
		release func()
		err     error
	}
	done := make(chan result, 1)
	go func() {
		release, err := locks.Acquire(ctx, "cache:deadline")
		done <- result{release, err}
	}()
	waitCacheLockRefs(t, &locks, "cache:deadline", 2)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("waiter context deadline did not fire")
	}
	select {
	case got := <-done:
		if got.release != nil || !errors.Is(got.err, context.DeadlineExceeded) || !errors.Is(got.err, ctx.Err()) {
			t.Fatalf("deadline waiter returned release=%t err=%v; want original deadline error", got.release != nil, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline waiter did not promptly leave the cache lock")
	}
	assertCacheLockRefs(t, &locks, "cache:deadline", 1)
	ownerRelease()
	ownerReleased = true
	assertCacheLockEntries(t, &locks, 0)
}

func TestCacheLocksSerializeSameKeyAndAllowDifferentKeysInParallel(t *testing.T) {
	var locks KeyLocks
	ownerRelease, err := locks.Acquire(context.Background(), "cache:same")
	if err != nil {
		t.Fatal(err)
	}
	ownerReleased := false
	defer func() {
		if !ownerReleased {
			ownerRelease()
		}
	}()
	otherRelease, err := locks.Acquire(context.Background(), "cache:other")
	if err != nil {
		t.Fatalf("independent cache key blocked behind owner: %v", err)
	}
	otherRelease()

	type result struct {
		release func()
		err     error
	}
	sameDone := make(chan result, 1)
	go func() {
		release, err := locks.Acquire(context.Background(), "cache:same")
		sameDone <- result{release, err}
	}()
	waitCacheLockRefs(t, &locks, "cache:same", 2)
	select {
	case got := <-sameDone:
		if got.release != nil {
			got.release()
		}
		t.Fatal("same-key waiter acquired while its owner still held the reference")
	default:
	}
	ownerRelease()
	ownerReleased = true
	select {
	case got := <-sameDone:
		if got.err != nil || got.release == nil {
			t.Fatalf("same-key waiter after owner release: release=%t err=%v", got.release != nil, got.err)
		}
		got.release()
	case <-time.After(time.Second):
		t.Fatal("same-key waiter did not acquire after owner release")
	}
	assertCacheLockEntries(t, &locks, 0)
}

func TestCacheLocksCancellationReleaseRaceCleansAllEntries(t *testing.T) {
	var locks KeyLocks
	for iteration := 0; iteration < 100; iteration++ {
		t.Run(fmt.Sprintf("%d", iteration), func(t *testing.T) {
			key := fmt.Sprintf("cache:race-%d", iteration)
			ownerRelease, err := locks.Acquire(context.Background(), key)
			if err != nil {
				t.Fatal(err)
			}
			var releaseOnce sync.Once
			releaseOwner := func() { releaseOnce.Do(ownerRelease) }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type result struct {
				release func()
				err     error
			}
			waiterDone := make(chan result, 1)
			go func() {
				release, err := locks.Acquire(ctx, key)
				waiterDone <- result{release, err}
			}()
			waiterCollected := false
			defer func() {
				cancel()
				releaseOwner()
				if !waiterCollected {
					select {
					case got := <-waiterDone:
						if got.release != nil {
							got.release()
						}
					case <-time.After(time.Second):
						t.Error("race waiter did not exit during cleanup")
					}
				}
			}()
			waitCacheLockRefs(t, &locks, key, 2)
			startRace := make(chan struct{})
			ownerReleased := make(chan struct{})
			cancelDone := make(chan struct{})
			go func() { <-startRace; cancel(); close(cancelDone) }()
			go func() { <-startRace; releaseOwner(); close(ownerReleased) }()
			close(startRace)
			select {
			case <-cancelDone:
			case <-time.After(time.Second):
				t.Fatal("cancellation race participant did not finish")
			}
			select {
			case <-ownerReleased:
			case <-time.After(time.Second):
				t.Fatal("owner release race participant did not finish")
			}
			cancel()
			select {
			case got := <-waiterDone:
				waiterCollected = true
				if got.err != nil {
					if got.release != nil || !errors.Is(got.err, context.Canceled) {
						t.Fatalf("race iteration %d returned release=%t err=%v", iteration, got.release != nil, got.err)
					}
				} else if got.release == nil {
					t.Fatalf("race iteration %d succeeded without a release function", iteration)
				} else {
					got.release()
				}
			case <-time.After(time.Second):
				t.Fatalf("race iteration %d waiter did not exit", iteration)
			}
			assertCacheLockEntries(t, &locks, 0)
		})
	}
}

func waitCacheLockRefs(t *testing.T, locks *KeyLocks, ref string, want int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		locks.mu.Lock()
		entry := locks.entries[ref]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		locks.mu.Unlock()
		if refs == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("cache lock %q refs=%d want %d", ref, refs, want)
		default:
			runtime.Gosched()
		}
	}
}

func assertCacheLockRefs(t *testing.T, locks *KeyLocks, ref string, want int) {
	t.Helper()
	locks.mu.Lock()
	defer locks.mu.Unlock()
	entry := locks.entries[ref]
	got := 0
	if entry != nil {
		got = entry.refs
	}
	if got != want {
		t.Fatalf("cache lock %q refs=%d want %d", ref, got, want)
	}
}

func assertCacheLockEntries(t *testing.T, locks *KeyLocks, want int) {
	t.Helper()
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if len(locks.entries) != want {
		t.Fatalf("cache lock map entries=%d want %d: %#v", len(locks.entries), want, locks.entries)
	}
}
