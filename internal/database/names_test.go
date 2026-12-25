package database

import (
	"database/sql"
	"fmt"
	"opensbx/internal/testsupport"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func namedAttempt(id, name string) Operation {
	return Operation{ID: id, PublicID: "public-" + id, RuntimeKind: "docker", Kind: "create", PublicName: name, NativeName: "private-" + id, Token: id}
}

func TestResolveTargetOnlyMatchesPublishedPublicIdentities(t *testing.T) {
	r := executionRepo(t, ":memory:")
	for _, row := range []Sandbox{
		{ID: "sbx-ab1", Name: "web"},
		{ID: "sbx-ab2", Name: "worker"},
		{ID: "sbx-ab3", Name: "sbx-ab3"},
		{ID: "sbx-ab4", Name: "sbx"},
		{ID: "sbx-ab10", Name: "reserve", Warm: true},
		{ID: "sbx-ab11", Name: "failed", RecoveryError: "rollback"},
		{ID: "sbx-ab12", Name: "foreign", RuntimeKind: "container"},
	} {
		row.NativeID, row.AttemptToken = "private-"+row.ID, row.ID
		row.Security = testsupport.CompatiblePolicy()
		if row.RuntimeKind == "" {
			row.RuntimeKind, row.Isolation = "docker", "default"
		}
		require.NoError(t, r.CreateOwnership(row))
	}
	for target, want := range map[string][]sandbox.Identity{
		"web":     {{ID: "sbx-ab1", Name: "web"}},
		"sbx-ab3": {{ID: "sbx-ab3", Name: "sbx-ab3"}},
		"sbx":     {{ID: "sbx-ab4", Name: "sbx"}},
		"sbx-ab":  {{ID: "sbx-ab1", Name: "web"}, {ID: "sbx-ab2", Name: "worker"}},
	} {
		got, err := r.NativeView().ResolveTarget("docker", target)
		require.NoError(t, err)
		require.Equal(t, want, got, target)
	}
	for _, target := range []string{"we", "Web", "sbx-*", "sbx-%", "sbx-_", "private-sbx-ab1", "reserve", "foreign", "failed", "sbx-ab10", "sbx-ab11", "sbx-ab12"} {
		got, err := r.ResolveTarget("docker", target)
		require.NoError(t, err)
		require.Empty(t, got, target)
	}
}

func TestNameReservationSurvivesRecoveryUntilAdoptionOrDeletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "names.db")
	r := executionRepo(t, path)
	reopen := func() {
		db, err := r.db.DB()
		require.NoError(t, err)
		require.NoError(t, db.Close())
		r = executionRepo(t, path)
	}
	op := namedAttempt("one", "web")
	other := namedAttempt("two", "web")
	reserved := func() {
		t.Helper()
		row, err := r.NamedOwner("docker", "web")
		require.ErrorIs(t, err, sandbox.ErrConflict)
		require.Nil(t, row)
		require.ErrorIs(t, r.BeginCreate(other), sandbox.ErrConflict)
	}
	require.NoError(t, r.BeginCreate(op))
	reopen()
	reserved()
	for _, tc := range [][2]string{{"docker", op.NativeName}, {"container", op.PublicName}} {
		got, err := r.NamedOwner(tc[0], tc[1])
		require.NoError(t, err)
		require.Nil(t, got)
	}
	changed := op
	changed.PublicName = "different"
	require.Error(t, r.BindCreation(&changed, "native"))
	require.Error(t, r.DeleteOperation(changed))
	reserved()
	require.NoError(t, r.BindCreation(&op, "native"))
	past := time.Now().UTC().Add(-time.Minute)
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind, AttemptToken: op.Token,
		Name: "different", Tags: map[string]string{"env": "prod"}, ExpiresAt: &past}
	require.Error(t, r.CommitCreation(op, row))
	changed = op
	changed.PublicName = row.Name
	require.Error(t, r.CommitCreation(changed, row))
	row.Name = op.PublicName
	require.NoError(t, r.CommitCreation(op, row))
	reopen()
	reserved()
	require.ErrorIs(t, r.SetTags("docker", row.ID, nil), sandbox.ErrConflict)
	require.NoError(t, r.UpdateProvenance(row, true))
	owner, err := r.NamedOwner("docker", "web")
	require.NoError(t, err)
	require.Equal(t, &row, owner, "the service decides what to do with expired owners")
	require.ErrorIs(t, r.BeginCreate(other), sandbox.ErrConflict)
	del, err := r.BeginOperation("docker", row.NativeID, "delete", nil)
	require.NoError(t, err)
	reserved()
	require.NoError(t, r.db.Exec(`CREATE TRIGGER interrupt AFTER DELETE ON operations
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`).Error)
	require.ErrorContains(t, r.DeleteOperation(*del), "interrupted")
	reserved()
	tags, err := r.Tags(row.ID)
	require.NoError(t, err)
	require.Equal(t, row.Tags, tags)
	require.NoError(t, r.db.Exec("DROP TRIGGER interrupt").Error)
	require.NoError(t, r.DeleteOperation(*del))
	require.NoError(t, r.DeleteOperation(*del))
	tags, err = r.Tags(row.ID)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.NoError(t, r.BeginCreate(other))
	require.NoError(t, r.DeleteOperation(other))
	require.NoError(t, r.BeginCreate(op))
}

func TestConcurrentNameAdmissionForColdAndWarmCreates(t *testing.T) {
	r := executionRepo(t, filepath.Join(t.TempDir(), "race.db"))
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	const contenders = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, contenders)
	for i := range contenders {
		id := fmt.Sprintf("row-%d", i)
		row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: id, NativeID: "native-" + id, Name: id, AttemptToken: id, RuntimeKind: "docker",
			Warm: true, Ephemeral: true, ExpiresAt: &until}
		if i%2 == 0 {
			require.NoError(t, r.CreateOwnership(row))
		}
		wg.Go(func() {
			<-start
			if i%2 == 0 {
				row.Name = "winner"
				row.Tags = map[string]string{"source": id}
				results <- r.ClaimWarm(row, false, now, now.Add(time.Minute))
			} else {
				results <- r.BeginCreate(namedAttempt(id, "winner"))
			}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var winners int
	for err := range results {
		if err == nil {
			winners++
		} else {
			require.ErrorIs(t, err, sandbox.ErrConflict)
		}
	}
	require.Equal(t, 1, winners)
	ops, err := r.Operations("docker")
	require.NoError(t, err)
	_, rows, err := r.ListTagged(t.Context(), "docker", nil)
	require.NoError(t, err)
	require.Equal(t, 1, len(ops)+len(rows))
}

func TestCommitCannotPublishAnUnreservedName(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := namedAttempt("generated", "")
	op.PublicID, op.NativeID = "public", "native"
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.BeginCreate(namedAttempt("explicit", "web")))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: op.NativeID, Name: "web", RuntimeKind: op.RuntimeKind, AttemptToken: op.Token}
	require.ErrorContains(t, r.CommitCreation(op, row), "does not match ownership")
	require.NoError(t, r.ValidateOperation(op))
	row.Name = "other"
	require.ErrorContains(t, r.CommitCreation(op, row), "does not match ownership")
}

func TestNamesAreRuntimeScoped(t *testing.T) {
	r := executionRepo(t, ":memory:")
	for _, runtime := range []string{"container", "docker"} {
		op := namedAttempt(runtime, "web")
		op.RuntimeKind, op.PublicID, op.NativeID = runtime, runtime, runtime
		require.NoError(t, r.BeginCreate(op))
		row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: runtime, NativeID: runtime, Name: "web", RuntimeKind: runtime, AttemptToken: runtime}
		require.NoError(t, r.CommitCreation(op, row))
		require.NoError(t, r.UpdateProvenance(row, true))
		row.ID += "-duplicate"
		row.NativeID = row.ID
		require.Error(t, r.CreateOwnership(row))
		row.Name = ""
		require.NoError(t, r.CreateOwnership(row))
		row.ID += "-another"
		row.NativeID = row.ID
		require.NoError(t, r.CreateOwnership(row))
	}
	for _, runtime := range []string{"container", "docker"} {
		row, pending, err := r.FindRoutingState("web", runtime)
		require.NoError(t, err)
		require.False(t, pending)
		require.Equal(t, runtime, row.ID)
	}
	row, pending, err := r.FindRoutingState("web", "firecracker")
	require.NoError(t, err)
	require.False(t, pending)
	require.Nil(t, row)
}

func TestOpenRejectsUnversionedOwnershipWithoutDestroyingData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "duplicates.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE sandboxes (id text PRIMARY KEY, runtime_kind text, name text);
		INSERT INTO sandboxes VALUES ('first', 'docker', 'web'), ('last', 'docker', 'web')`)
	require.NoError(t, err)
	_, err = Open(path)
	require.ErrorContains(t, err, "incompatible execution database")
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM sandboxes WHERE runtime_kind = 'docker' AND name = 'web'`).Scan(&count))
	require.Equal(t, 2, count)
}

func TestAmbiguousOwnerFailsClosedEvenAfterIndexLoss(t *testing.T) {
	r := executionRepo(t, ":memory:")
	require.NoError(t, r.db.Exec("DROP INDEX idx_sandboxes_runtime_name").Error)
	for _, id := range []string{"one", "two"} {
		require.NoError(t, r.CreateOwnership(Sandbox{ID: id, NativeID: id, AttemptToken: id, Name: "web",
			RuntimeKind: "docker", Isolation: "default", Security: testsupport.CompatiblePolicy()}))
	}
	owner, _, err := r.FindRoutingState("web", "docker")
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.Nil(t, owner)
	owner, err = r.NamedOwner("docker", "web")
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.Nil(t, owner)
}
