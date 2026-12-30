package service

import (
	"context"
	"log"
	"time"

	"opensbx/internal/sandbox"
)

func (s *Service) RuntimeEvents(ctx context.Context, after *int64) (sandbox.EventBatch, error) {
	return s.repo.WithContext(ctx).RuntimeEvents(s.caps.Runtime, after)
}

func (s *Service) StartExpiryWarnings(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		repo := s.repo.WithContext(ctx)
		for ctx.Err() == nil {
			at, changed, err := repo.NextWarning(s.caps.Runtime)
			if err == nil && !at.IsZero() && !at.After(time.Now()) {
				err = repo.WarnExpiring(s.caps.Runtime, time.Now())
				if err == nil {
					continue
				}
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("schedule expiration warning: %v", err)
				at = time.Now().Add(time.Second)
			}
			var wake <-chan time.Time
			if !at.IsZero() {
				wake = time.After(time.Until(at))
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			case <-wake:
			}
		}
	}()
	return func() { cancel(); <-done }
}
