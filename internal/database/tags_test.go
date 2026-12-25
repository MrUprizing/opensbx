package database

import (
	"context"
	"fmt"
	"opensbx/internal/testsupport"
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestListTaggedPinsInventoryAndReturnsAllTagsOfExactMatches(t *testing.T) {
	r := executionRepo(t, ":memory:")
	const value = `a = b, c' OR 1=1 --`
	want := Sandbox{AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", Tags: map[string]string{"env": value, "empty": "", "extra": "yes"}}
	for _, row := range []Sandbox{
		want,
		{NativeID: "missing-key", AttemptToken: "missing-key", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "missing-key", RuntimeKind: "docker", Tags: map[string]string{"env": value}},
		{NativeID: "different-case", AttemptToken: "different-case", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "different-case", RuntimeKind: "docker", Tags: map[string]string{"ENV": value, "empty": ""}},
		{NativeID: "wrong-value", AttemptToken: "wrong-value", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "wrong-value", RuntimeKind: "docker", Tags: map[string]string{"env": "dev", "empty": ""}},
		{NativeID: "untagged", AttemptToken: "untagged", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "untagged", RuntimeKind: "docker"},
		{NativeID: "hidden", AttemptToken: "hidden", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "hidden", RuntimeKind: "docker", Tags: want.Tags, Warm: true},
		{NativeID: "foreign", AttemptToken: "foreign", Security: testsupport.CompatiblePolicy(), ID: "foreign", RuntimeKind: "container", Tags: want.Tags},
	} {
		require.NoError(t, r.CreateOwnership(row))
	}
	reads := 0
	require.NoError(t, r.db.Callback().Query().Before("gorm:query").Register("test:count", func(tx *gorm.DB) {
		if !tx.DryRun {
			reads++
		}
	}))
	ctx, rows, err := r.ListTagged(t.Context(), "docker", map[string]string{"env": value, "empty": ""})
	require.NoError(t, err)
	require.Equal(t, []Sandbox{want}, rows)
	require.Equal(t, 2, reads)
	require.NoError(t, r.SetTags("docker", want.ID, map[string]string{"new": "value"}))
	require.NoError(t, r.Delete("untagged"))
	reads = 0
	_, pinned, err := r.NativeView().ListInventory(ctx)
	require.NoError(t, err)
	require.Zero(t, reads)
	require.Equal(t, []Sandbox{want}, pinned)
	for _, filters := range []map[string]string{nil, {}} {
		_, all, err := r.ListTagged(t.Context(), "docker", filters)
		require.NoError(t, err)
		require.Len(t, all, 4)
		updated := want
		updated.Tags = map[string]string{"new": "value"}
		require.Contains(t, all, updated)
	}
	_, rows, err = r.ListTagged(t.Context(), "docker", map[string]string{"extra": "yes"})
	require.NoError(t, err)
	require.Empty(t, rows)
	_, _, err = r.ListTagged(t.Context(), "docker", map[string]string{"bad key": "yes"})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = r.ListTagged(canceled, "docker", nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestTagsCheckOwnerAndPendingWork(t *testing.T) {
	r := executionRepo(t, ":memory:")
	for _, row := range []Sandbox{
		{NativeID: "warm", RuntimeKind: "docker", AttemptToken: "warm", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "warm", Warm: true}, {NativeID: "run", RuntimeKind: "docker", AttemptToken: "run", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "run", Ephemeral: true}, {NativeID: "failed", RuntimeKind: "docker", AttemptToken: "failed", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "failed", RecoveryError: "rollback failed"},
		{NativeID: "unbound", RuntimeKind: "docker", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "unbound", AttemptToken: "token"}, {RuntimeKind: "docker", AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "present", NativeID: "native"},
	} {
		row.Name, row.RuntimeKind = row.ID, "docker"
		require.NoError(t, r.CreateOwnership(row))
		if row.ID == "unbound" {
			require.NoError(t, r.BeginCreate(namedAttempt("token", "")))
		}
		if row.ID == "present" {
			_, err := r.BeginOperation("docker", row.NativeID, "start", nil)
			require.NoError(t, err)
		}
		_, err := r.NamedOwner("docker", row.Name)
		require.ErrorIs(t, err, sandbox.ErrConflict)
		require.ErrorIs(t, r.SetTags("docker", row.ID, map[string]string{"set": "no"}), sandbox.ErrConflict)
		require.ErrorIs(t, r.SetTags("container", row.ID, nil), sandbox.ErrNotFound)
	}
	require.ErrorIs(t, r.SetTags("docker", "missing", nil), sandbox.ErrNotFound)
	require.ErrorIs(t, r.SetTags("docker", "native", nil), sandbox.ErrNotFound)
}

func TestTagWritesAndWarmClaimsRollbackWithOwnership(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	expires, deadline := now.Add(time.Hour), now.Add(time.Minute)
	warm := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "reserve", NativeID: "private", Name: "reserve", AttemptToken: "warm", RuntimeKind: "docker",
		Warm: true, Ephemeral: true, ExpiresAt: &expires, Tags: map[string]string{"old": "value"}}
	require.NoError(t, r.CreateOwnership(warm))
	user := warm
	user.Name, user.Tags = "web", map[string]string{"env": "prod"}
	op := namedAttempt("create", user.Name)
	op.NativeID, op.PublicID = "native", "public"
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: op.NativeID, Name: user.Name, AttemptToken: op.Token, RuntimeKind: op.RuntimeKind, Tags: user.Tags}
	require.NoError(t, r.BeginCreate(op))
	require.ErrorIs(t, r.ClaimWarm(user, false, now, deadline), sandbox.ErrConflict)
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_tags BEFORE INSERT ON sandbox_tags
		BEGIN SELECT RAISE(ABORT,'tag write failed'); END`).Error)
	require.ErrorContains(t, r.CommitCreation(op, row), "tag write failed")
	missing, err := r.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, missing)
	require.NoError(t, r.ValidateOperation(op))
	require.NoError(t, r.DeleteOperation(op))
	require.ErrorContains(t, r.ClaimWarm(user, false, now, deadline), "tag write failed")
	got, err := r.FindByID(warm.ID)
	require.NoError(t, err)
	got.Tags, err = r.Tags(warm.ID)
	require.NoError(t, err)
	require.Equal(t, &warm, got)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_tags").Error)
	require.NoError(t, r.CreateOwnership(row))
	require.ErrorIs(t, r.ClaimWarm(user, false, now, deadline), sandbox.ErrConflict)
	require.NoError(t, r.NativeView().DeleteSandbox(row.NativeID))
	tags, err := r.Tags(row.ID)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.NoError(t, r.ClaimWarm(user, false, now, deadline))
	user.Warm, user.Ephemeral, user.ExpiresAt = false, false, &deadline
	owner, err := r.NamedOwner("docker", "web")
	require.NoError(t, err)
	require.Equal(t, &user, owner)
	require.ErrorIs(t, r.SetTags("docker", user.ID, map[string]string{"invalid key": "broken"}), sandbox.ErrInvalidInput)
	tags, err = r.Tags(user.ID)
	require.NoError(t, err)
	require.Equal(t, user.Tags, tags)
	require.NoError(t, r.SetTags("docker", user.ID, nil))
	tags, err = r.Tags(user.ID)
	require.NoError(t, err)
	require.Empty(t, tags)
}

func TestTagReplacementAndDeletionByPublicKey(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", Tags: map[string]string{"one": "1", "two": "2"}}
	require.NoError(t, r.Save(row))
	require.NoError(t, r.CreateOwnership(Sandbox{AttemptToken: "other", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "native", NativeID: "other", RuntimeKind: "docker", Tags: row.Tags}))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_replace BEFORE INSERT ON sandbox_tags
		BEGIN SELECT RAISE(ABORT, 'no replace'); END`).Error)
	next := map[string]string{"two": "changed"}
	require.ErrorContains(t, r.SetTags("docker", row.ID, next), "no replace")
	tags, err := r.Tags(row.ID)
	require.NoError(t, err)
	require.Equal(t, row.Tags, tags)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_replace").Error)
	require.NoError(t, r.SetTags("docker", row.ID, next))
	tags, err = r.Tags(row.ID)
	require.NoError(t, err)
	require.Equal(t, next, tags)
	require.NoError(t, r.NativeView().Delete("native"))
	tags, err = r.Tags(row.ID)
	require.NoError(t, err)
	require.Empty(t, tags)
	tags, err = r.Tags("native")
	require.NoError(t, err)
	require.Equal(t, row.Tags, tags)
}

func TestConcurrentTagReadersNeverSeePartialReplacements(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{NativeID: "id", AttemptToken: "id", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "id", RuntimeKind: "docker", Tags: map[string]string{"key": "initial", "value": "initial"}}
	require.NoError(t, r.CreateOwnership(row))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 8 {
				v := fmt.Sprintf("%d-%d", i, j)
				if err := r.SetTags("docker", row.ID, map[string]string{"key": v, "value": v}); err != nil {
					t.Error(err)
					return
				}
				_, got, err := r.ListTagged(t.Context(), "docker", nil)
				if err != nil || len(got) != 1 || len(got[0].Tags) != 2 || got[0].Tags["key"] != got[0].Tags["value"] {
					t.Errorf("inconsistent inventory: %v, %v", got, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestUnreadableMetadataNeverLooksLikeAnIdleOrUntaggedOwner(t *testing.T) {
	for _, table := range []string{"sandbox_tags", "operations", "sandboxes"} {
		t.Run(table, func(t *testing.T) {
			r := executionRepo(t, ":memory:")
			row := Sandbox{NativeID: "public", AttemptToken: "public", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", Name: "web", RuntimeKind: "docker", Tags: map[string]string{"env": "prod"}}
			require.NoError(t, r.CreateOwnership(row))
			require.NoError(t, r.db.Exec("DROP TABLE "+table).Error)
			owner, err := r.NamedOwner("docker", row.Name)
			require.ErrorContains(t, err, "no such table")
			require.Nil(t, owner)
			require.ErrorContains(t, r.SetTags("docker", row.ID, nil), "no such table")
			if table != "operations" {
				_, rows, err := r.ListTagged(t.Context(), "docker", nil)
				require.ErrorContains(t, err, "no such table")
				require.Nil(t, rows)
			}
			if table == "sandboxes" {
				require.ErrorContains(t, r.BeginCreate(namedAttempt("new", "new")), "no such table")
				require.ErrorContains(t, r.Save(row), "no such table")
			}
		})
	}
}
