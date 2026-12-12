package runtimeio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
)

// Lifecycle admits independent native IDs concurrently. Recovery and shutdown
// drain all admitted operations, including creations with no native ID yet.
// The zero value is ready for use. Always acquire the gate before a key.
type Lifecycle struct {
	once    sync.Once
	gate    *semaphore.Weighted
	closing atomic.Bool
	keys    KeyLocks
}

const exclusive = 1 << 60

var errClosing = errors.New("backend is shutting down")

func (l *Lifecycle) init() {
	l.gate = semaphore.NewWeighted(exclusive)
}

func (l *Lifecycle) Closing() bool { return l.closing.Load() }

func (l *Lifecycle) enter(ctx context.Context, weight int64) (func(), error) {
	l.once.Do(l.init)
	if l.Closing() {
		return nil, errClosing
	}
	if err := l.gate.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	if l.Closing() {
		l.gate.Release(weight)
		return nil, errClosing
	}
	return func() { l.gate.Release(weight) }, nil
}

func (l *Lifecycle) Exclusive(ctx context.Context) (func(), error) {
	return l.enter(ctx, exclusive)
}

// Shutdown stops admission even if the caller's drain budget expires.
func (l *Lifecycle) Shutdown(ctx context.Context) (func(), error) {
	l.once.Do(l.init)
	l.closing.Store(true)
	if !l.gate.TryAcquire(exclusive) {
		if err := l.gate.Acquire(ctx, exclusive); err != nil {
			return nil, err
		}
	}
	return func() { l.gate.Release(exclusive) }, nil
}

func (l *Lifecycle) Lock(ctx context.Context, id string) (func(), error) {
	leave, err := l.enter(ctx, 1)
	if err != nil {
		return nil, err
	}
	unlock, err := l.Bind(ctx, id)
	if err != nil {
		leave()
		return nil, err
	}
	return func() { unlock(); leave() }, nil
}

// BeginCreate protects native creation until Bind can pin the returned ID.
func (l *Lifecycle) BeginCreate(ctx context.Context) (func(), error) {
	return l.enter(ctx, 1)
}

// Bind must be called inside an admitted operation, before publishing the ID.
func (l *Lifecycle) Bind(ctx context.Context, id string) (func(), error) {
	unlock, err := l.keys.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	if l.Closing() {
		unlock()
		return nil, errClosing
	}
	return unlock, nil
}
