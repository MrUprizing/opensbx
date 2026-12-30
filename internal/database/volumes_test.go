package database

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

func volumeFixture(t *testing.T, r *Repository) (Volume, sandbox.ResolvedMount) {
	t.Helper()
	v := Volume{ID: "vol-0123456789abcdef0123456789abcdef", Token: "0123456789abcdef0123456789abcdef", Runtime: "docker", Name: "cache"}
	require.NoError(t, r.ReserveVolume(&v))
	v.CapacityMiB = 128
	require.NoError(t, r.PublishVolume(v))
	return v, sandbox.ResolvedMount{Mount: sandbox.Mount{Volume: v.Name, Destination: "/cache"}, Ref: v.Ref()}
}

func TestVolumeWriterReservationIsAtomic(t *testing.T) {
	r := executionRepo(t, ":memory:")
	v, m := volumeFixture(t, r)
	var wg sync.WaitGroup
	results := make([]error, 32)
	for i := range results {
		wg.Go(func() {
			name := fmt.Sprintf("writer%d", i)
			results[i] = r.BeginCreate(namedAttempt(name, name), m)
		})
	}
	wg.Wait()
	var won int
	for _, err := range results {
		if err == nil {
			won++
		} else {
			require.ErrorIs(t, err, sandbox.ErrConflict)
		}
	}
	require.Equal(t, 1, won)
	ops, err := r.Operations("docker")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.ErrorIs(t, r.UnpublishVolume(v), sandbox.ErrConflict)
	users, err := r.VolumeUsers(v.ID, true)
	require.NoError(t, err)
	require.Empty(t, users)
	require.ErrorIs(t, r.ReserveVolume(&Volume{ParentID: v.ID, Runtime: v.Runtime}), sandbox.ErrConflict)
	require.NoError(t, r.DeleteOperation(ops[0]))
	require.NoError(t, r.UnpublishVolume(v))
	require.ErrorIs(t, r.BeginCreate(namedAttempt("late", "late"), m), sandbox.ErrVolumeNotFound)
}

func TestVolumeCopyPinsWriterAndSupportsConcurrentReaders(t *testing.T) {
	r := executionRepo(t, ":memory:")
	v, m := volumeFixture(t, r)
	op := namedAttempt("writer", "writer")
	op.NativeID = "native"
	require.NoError(t, r.BeginCreate(op, m))
	owner := Sandbox{ID: op.PublicID, NativeID: op.NativeID, Name: op.PublicName, AttemptToken: op.Token, RuntimeKind: op.RuntimeKind, Isolation: "default", Security: testsupport.CompatiblePolicy()}
	require.NoError(t, r.CommitCreation(op, owner))
	require.NoError(t, r.UpdateProvenance(owner, true))
	mounts, err := r.NativeView().VolumeMounts(owner.ID)
	require.NoError(t, err)
	require.Equal(t, []sandbox.ResolvedMount{m}, mounts)
	users, err := r.VolumeUsers(v.ID, true)
	require.NoError(t, err)
	require.Equal(t, []string{owner.ID}, users)
	version := Volume{ID: "vol-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Token: v.Token, ParentID: v.ID, Runtime: v.Runtime, Name: "stable"}
	require.NoError(t, r.ReserveVolume(&version))
	for _, kind := range []string{"start", "restart"} {
		_, err = r.BeginOperation("docker", "native", kind, nil)
		require.ErrorIs(t, err, sandbox.ErrConflict)
	}
	require.NoError(t, r.PublishVolume(version))
	readerMount := sandbox.ResolvedMount{Mount: sandbox.Mount{Volume: v.Name, Version: version.Name, ReadOnly: true, Destination: "/ro"}, Ref: version.Ref()}
	for _, name := range []string{"one", "two"} {
		reader := namedAttempt(name, name)
		require.NoError(t, r.BeginCreate(reader, readerMount))
		got, err := r.VolumeMounts(reader.PublicID)
		require.NoError(t, err)
		require.Equal(t, []sandbox.ResolvedMount{readerMount}, got)
	}
	require.ErrorIs(t, r.UnpublishVolume(version), sandbox.ErrConflict)
	stop, err := r.BeginOperation("docker", "native", "stop", nil)
	require.NoError(t, err)
	require.NoError(t, r.CompleteOperation(*stop, nil, nil))
	require.ErrorIs(t, r.BeginCreate(namedAttempt("second", "second"), m), sandbox.ErrConflict)
	del, err := r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	require.NoError(t, r.DeleteOperation(*del))
	require.ErrorIs(t, r.UnpublishVolume(v), sandbox.ErrConflict)
	require.NoError(t, r.BeginCreate(namedAttempt("second", "second"), m))
}
