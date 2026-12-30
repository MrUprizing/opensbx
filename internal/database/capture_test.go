package database

import (
	"path/filepath"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

func TestStopEvidenceSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name, trigger             string
		running, missing, pending bool
	}{
		{"explicit", "stop", true, false, true},
		{"expiration", "ttl", true, false, true},
		{"shutdown", "", true, false, false},
		{"already stopped", "stop", false, false, false},
		{"missing after observation", "stop", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sandbox.db")
			r := executionRepo(t, path)
			require.NoError(t, r.CreateOwnership(Sandbox{RuntimeKind: "docker", ID: "public", NativeID: "native", AttemptToken: "owner", Isolation: "default",
				Security: testsupport.CompatiblePolicy(), SnapshotPolicy: sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}}))
			op, err := r.BeginStop("docker", "native", tc.trigger)
			require.NoError(t, err)
			if tc.running {
				require.NoError(t, r.ObserveRunning(op))
			}
			pool, err := r.db.DB()
			require.NoError(t, err)
			require.NoError(t, pool.Close())
			r = executionRepo(t, path)
			op, err = r.FindOperation(op.ID)
			require.NoError(t, err)
			if tc.missing {
				require.NoError(t, r.CompleteMissingStop(*op))
			} else {
				require.NoError(t, r.CompleteOperation(*op, nil, nil))
			}
			require.Error(t, r.CompleteOperation(*op, nil, nil))
			job, err := r.NextCapture("docker", time.Now())
			require.NoError(t, err)
			require.Equal(t, tc.pending, job != nil)
			if job != nil {
				require.Equal(t, tc.trigger, job.SnapshotTrigger)
				require.EqualValues(t, 1, job.Generation)
			}
		})
	}
}
