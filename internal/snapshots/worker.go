package snapshots

import (
	"context"
	"errors"
	"log"
	"time"

	"opensbx/internal/sandbox"
)

// Run is the sole consumer for this execution database. One of the two
// capture slots remains available to interactive requests during a backlog.
func (s *Store) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var nextPrune time.Time
	for ctx.Err() == nil {
		if !time.Now().Before(nextPrune) {
			report, err := s.Prune(ctx, false)
			if err != nil && ctx.Err() == nil {
				log.Printf("snapshot retention: %v", err)
			} else if report.OverBudgetBytes > 0 {
				log.Printf("protected automatic snapshots exceed budget by %d bytes", report.OverBudgetBytes)
			}
			nextPrune = time.Now().Add(15 * time.Minute)
		}
		more, err := s.processNext(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			log.Printf("snapshot queue: %v", err)
		}
		if more && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) processNext(ctx context.Context, now time.Time) (bool, error) {
	repo := s.repo.WithContext(ctx)
	job, err := repo.NextCapture(s.caps.Runtime, now)
	if err != nil || job == nil {
		return false, err
	}
	attempt, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	_, _, err = s.capture(attempt, sandbox.SandboxID(job.ID), "", nil, job)
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil || errors.Is(err, sandbox.ErrSnapshotBusy) {
		// Shutdown and occupied capture slots do not consume retry attempts.
		return false, ctx.Err()
	}
	var retry *time.Time
	reason := "capture failed"
	switch {
	case errors.Is(err, errBudget):
		reason = errBudget.Error()
	case errors.Is(err, sandbox.ErrSnapshotTooLarge):
		reason = sandbox.ErrSnapshotTooLarge.Error()
	case errors.Is(err, sandbox.ErrUnsupported):
		reason = "unsupported capture source"
	case job.SnapshotAttempts < 3:
		next := time.Now().UTC().Add(time.Second << job.SnapshotAttempts)
		retry = &next
	case errors.Is(err, context.DeadlineExceeded):
		reason = "capture timed out"
	}
	log.Printf("automatic snapshot %s generation %d attempt %d: %s", job.ID, job.Generation, job.SnapshotAttempts+1, reason)
	return true, repo.FailCapture(*job, reason, retry)
}
