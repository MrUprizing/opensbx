package database

import (
	"fmt"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestImageMetricsRetentionAndScope(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	row := Sandbox{RuntimeKind: "container", ImageRoot: "first"}
	require.NoError(t, recordCreation(r.db, row, now, 20, false, false))
	row.RuntimeKind = "docker"
	for i := range 65 {
		row.ImageRoot = fmt.Sprintf("digest-%02d", i)
		require.NoError(t, recordCreation(r.db, row, now.Add(time.Duration(i)), 40, false, true))
	}
	row.ImageRoot = "digest-01"
	require.NoError(t, recordCreation(r.db, row, now.Add(time.Second), 5, true, false))
	got, err := r.ImageMetrics("docker")
	require.NoError(t, err)
	require.Len(t, got, 64)
	require.Equal(t, sandbox.ImageMetrics{ImageRoot: row.ImageRoot, Runtime: "docker", Creations: 2, AverageMS: 22.5,
		WarmHits: 1, WarmMisses: 1, LastUsed: now.Add(time.Second)}, got[0])
	require.Equal(t, "digest-02", got[63].ImageRoot)
	require.NoError(t, r.ClearWarmHistory(WarmHistory{Runtime: "docker"}))
	other, err := r.ImageMetrics("container")
	require.NoError(t, err)
	require.Len(t, other, 1)
	require.Equal(t, "first", other[0].ImageRoot)
}

func TestImageMetricsStorageFailures(t *testing.T) {
	r := executionRepo(t, ":memory:")
	require.NoError(t, recordCreation(r.db, Sandbox{RuntimeKind: "docker", ImageRoot: "app"}, time.Now(), 11, false, true))
	require.NoError(t, r.db.Exec("DROP TABLE warm_histories").Error)
	require.Error(t, r.ClearWarmHistory(WarmHistory{Runtime: "docker"}))
	got, err := r.ImageMetrics("docker")
	require.NoError(t, err)
	require.Len(t, got, 1)
	for _, stmt := range []string{"UPDATE image_metrics SET last_used='invalid'", "DROP TABLE image_metrics"} {
		require.NoError(t, r.db.Exec(stmt).Error)
		got, err = r.ImageMetrics("docker")
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestActivityAcrossRestartsAndMissingStop(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC().Truncate(time.Millisecond)
	row := Sandbox{ID: "box", Publication: &sandbox.Publication{Started: now}}
	require.NoError(t, publishMetadata(r.db, row, false, now))
	for _, usage := range []int64{100, 500, 200} {
		require.NoError(t, r.ObserveUsage(row.ID, UsageSample{SessionID: 1, At: now, Stats: sandbox.Stats{Memory: sandbox.MemoryUsage{Usage: uint64(usage), Limit: 1024}}}))
	}
	for _, id := range []string{"running", "success", "failed"} {
		require.NoError(t, r.SaveCommand(Command{ID: id, SandboxID: row.ID}))
	}
	require.NoError(t, r.UpdateCommandFinished("success", 0, 2))
	require.NoError(t, r.UpdateCommandFinished("failed", 7, 3))
	require.NoError(t, r.SaveCommand(Command{ID: "other", SandboxID: "other", ExitCode: new(7)}))
	op := Operation{PublicID: row.ID, Kind: "restart"}
	require.NoError(t, recordTransition(r.db, op, now.Add(time.Second), true, false))
	op.Kind = "stop"
	require.NoError(t, recordTransition(r.db, op, now.Add(4*time.Second), false, true))
	op.Kind = "start"
	require.NoError(t, recordTransition(r.db, op, now.Add(8*time.Second), true, false))
	op.Kind = "stop"
	require.NoError(t, recordTransition(r.db, op, now.Add(10*time.Second), false, false))
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Equal(t, sandbox.Activity{ActiveTimeMS: 4000, Commands: 3, FailedCommands: 1, PeakMemoryBytes: new(int64(500))}, m.Activity)
}

func TestUsageFollowsBootAndExcludesReserve(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC().Truncate(time.Millisecond)
	row := Sandbox{ID: "warm", Publication: &sandbox.Publication{Started: now, Resources: sandbox.ResourceLimits{MemoryMB: 512},
		Baseline: sandbox.Counters{CPUNS: new(uint64(100)), RXBytes: new(uint64(50))}}}
	require.NoError(t, publishMetadata(r.db, row, true, now))
	session, err := r.ActiveSession(row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, session)
	sample := UsageSample{SessionID: session, At: now, Stats: sandbox.Stats{
		Memory:   sandbox.MemoryUsage{Usage: 150, Limit: 1024},
		Counters: sandbox.Counters{CPUNS: new(uint64(200)), RXBytes: new(uint64(50)), TXBytes: new(uint64(77))}}}
	require.NoError(t, r.ObserveUsage(row.ID, sample))
	sample.At = now.Add(-time.Second)
	sample.Stats.Memory.Usage = 40
	sample.Stats.Counters.CPUNS = new(uint64(30))
	sample.Stats.Counters.RXBytes = new(^uint64(0))
	require.NoError(t, r.ObserveUsage(row.ID, sample))
	op := Operation{PublicID: row.ID, Kind: "restart"}
	require.NoError(t, recordTransition(r.db, op, now.Add(time.Second), true, false))
	sample.Stats.Memory.Usage = 900
	require.NoError(t, r.ObserveUsage(row.ID, sample))
	records, err := readSessions(r.db, row.ID)
	require.NoError(t, err)
	require.Len(t, records, 2)
	first, second := records[0], records[1]
	require.Equal(t, now, *first.SampledAt)
	require.EqualValues(t, 512, first.MemoryMiB)
	require.EqualValues(t, 150, *first.PeakMemoryBytes)
	require.EqualValues(t, 100, *first.CPUNS)
	require.Zero(t, *first.RXBytes)
	require.Nil(t, first.TXBytes)
	require.Nil(t, second.SampledAt)
	require.Nil(t, second.PeakMemoryBytes)
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 150, *m.Activity.PeakMemoryBytes)
}

func TestFinalSampleSharesStopCommit(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := publishTestOwner(t, r, "box", time.Now())
	op, err := r.BeginStop("docker", row.NativeID, "stop")
	require.NoError(t, err)
	require.NoError(t, r.ObserveRunning(op))
	sample := UsageSample{SessionID: 1, At: time.Now(), Stats: sandbox.Stats{Memory: sandbox.MemoryUsage{Usage: 100, Limit: 1024}}}
	require.NoError(t, r.ObserveUsage(row.ID, sample))
	op.FinalSample = &sample
	require.NoError(t, r.db.Exec(`CREATE TRIGGER reject_stop BEFORE INSERT ON event_feed BEGIN SELECT RAISE(ABORT,'reject'); END`).Error)
	require.ErrorContains(t, r.CompleteOperation(*op, nil, nil), "reject")
	s, err := readSessions(r.db, row.ID)
	require.NoError(t, err)
	require.Nil(t, s[0].SampledAt)
	require.NoError(t, r.db.Exec("DROP TRIGGER reject_stop").Error)
	require.NoError(t, r.CompleteOperation(*op, nil, nil))
	s, err = readSessions(r.db, row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 100, *s[0].PeakMemoryBytes)
	require.NotNil(t, s[0].EndedAt)
	id, err := r.ActiveSession(row.ID)
	require.NoError(t, err)
	require.Zero(t, id)
}
