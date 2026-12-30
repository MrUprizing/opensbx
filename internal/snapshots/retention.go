package snapshots

import (
	"context"
	"errors"
	"log"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

var errBudget = errors.New("automatic snapshot budget exhausted")

// Rows arrive newest first, with the immutable ID breaking timestamp ties.
// Eligibility by age and count precedes global oldest-first eviction.
func retentionPlan(rows []database.Snapshot, protected map[string]string, now time.Time, budget int64) sandbox.PruneReport {
	report := sandbox.PruneReport{BudgetBytes: budget}
	seen := make(map[string]int)
	var remaining []sandbox.PruneItem
	for _, row := range rows {
		if row.Trigger != "stop" && row.Trigger != "ttl" {
			continue
		}
		report.UsedBytes += row.Size
		seen[row.SandboxID]++
		item := sandbox.PruneItem{ID: sandbox.SnapshotID(row.ID), SandboxID: sandbox.SandboxID(row.SandboxID), Size: row.Size}
		switch {
		case protected[row.ID] != "":
			item.Reason = protected[row.ID]
			report.Protected = append(report.Protected, item)
			continue
		case row.ExpiresAt != nil && !row.ExpiresAt.After(now):
			item.Reason = "expired"
		case row.KeepLast > 0 && seen[row.SandboxID] > row.KeepLast:
			item.Reason = "keep-last"
		default:
			remaining = append(remaining, item)
			continue
		}
		report.Candidates = append(report.Candidates, item)
		report.ReclaimableBytes += row.Size
	}
	for i := len(remaining) - 1; i >= 0 && report.UsedBytes-report.ReclaimableBytes > budget; i-- {
		item := remaining[i]
		item.Reason = "budget"
		report.Candidates = append(report.Candidates, item)
		report.ReclaimableBytes += item.Size
	}
	report.OverBudgetBytes = max(0, report.UsedBytes-report.ReclaimableBytes-budget)
	return report
}

func (s *Store) Prune(ctx context.Context, dryRun bool) (sandbox.PruneReport, error) {
	return s.retain(ctx, dryRun, nil, database.Snapshot{})
}

// Publish a verified replacement and retire eligible versions atomically.
// If the new version cannot fit, roll back every change to the old inventory.
func (s *Store) retain(ctx context.Context, dryRun bool, job *database.Sandbox, incoming database.Snapshot) (sandbox.PruneReport, error) {
	var report sandbox.PruneReport
	s.mu.Lock()
	err := s.repo.WithContext(ctx).WithRetention(func(repo *database.Repository) error {
		if job != nil {
			if err := repo.PublishCapture(*job, incoming); err != nil {
				return err
			}
		}
		rows, err := repo.Snapshots(true)
		if err != nil {
			return err
		}
		ids, err := repo.ProtectedCaptures()
		if err != nil {
			return err
		}
		protected := make(map[string]string)
		for _, id := range ids {
			protected[id] = "last-valid"
		}
		for id := range s.pins {
			protected[id] = "in-use"
		}
		if job != nil {
			protected[incoming.ID] = "new"
		}
		report = retentionPlan(rows, protected, time.Now(), s.budget)
		report.DryRun = dryRun
		if dryRun {
			return nil
		}
		if job != nil && report.OverBudgetBytes != 0 {
			return errBudget
		}
		for _, item := range report.Candidates {
			if err := repo.UnpublishSnapshot(string(item.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	s.mu.Unlock()
	if err != nil {
		return sandbox.PruneReport{}, err
	}
	if !dryRun {
		for _, item := range report.Candidates {
			if err := s.discard(string(item.ID)); err != nil {
				log.Printf("snapshot %s cleanup deferred until restart: %q", item.ID, err)
				report.Deferred = append(report.Deferred, item.ID)
			}
		}
	}
	return report, nil
}
