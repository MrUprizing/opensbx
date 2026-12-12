package runtimeio

import (
	"context"
	"sync"
)

type lockEntry struct {
	held chan struct{}
	refs int // Owner plus registered waiters, protected by KeyLocks.mu.
}

type KeyLocks struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

// Acquire serializes one private reference across clients without blocking other
// references. On success the caller must release exactly once. Cancellation never
// returns ownership, including when cancellation races with acquisition.
func (l *KeyLocks) Acquire(ctx context.Context, ref string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*lockEntry)
	}
	entry := l.entries[ref]
	if entry == nil {
		entry = &lockEntry{held: make(chan struct{}, 1)}
		l.entries[ref] = entry
	}
	entry.refs++
	l.mu.Unlock()

	select {
	case entry.held <- struct{}{}:
	case <-ctx.Done():
		l.drop(ref, entry, false)
		return nil, ctx.Err()
	}
	release := func() { l.drop(ref, entry, true) }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// References reports the owner and waiter count for contention diagnostics.
func (l *KeyLocks) References(ref string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry := l.entries[ref]; entry != nil {
		return entry.refs
	}
	return 0
}

func (l *KeyLocks) drop(ref string, entry *lockEntry, owned bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if owned {
		<-entry.held
	}
	entry.refs--
	// Registration and removal share the mutex: a key cannot be replaced while
	// an owner or waiter still holds a reference to its previous entry.
	if entry.refs == 0 {
		delete(l.entries, ref)
	}
}
