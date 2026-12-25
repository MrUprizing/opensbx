package database

import (
	"opensbx/internal/testsupport"
	"testing"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestExecutionDatabaseRequiresExplicitOwnership(t *testing.T) {
	r := executionRepo(t, ":memory:")
	owner := Sandbox{
		ID: "public", NativeID: "private", RuntimeKind: "docker", AttemptToken: "token",
		Isolation: "default", Security: &sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"},
	}
	for name, omit := range map[string]func(*Sandbox){
		"public":            func(s *Sandbox) { s.ID = "" },
		"native":            func(s *Sandbox) { s.NativeID = "" },
		"runtime":           func(s *Sandbox) { s.RuntimeKind = "" },
		"attempt":           func(s *Sandbox) { s.AttemptToken = "" },
		"policy":            func(s *Sandbox) { s.Security = nil },
		"unresolved policy": func(s *Sandbox) { s.Security = &sandbox.SecurityPolicy{} },
		"unknown policy": func(s *Sandbox) {
			s.Security = testsupport.CompatiblePolicy()
			s.Security.Version++
		},
		"isolation": func(s *Sandbox) { s.Isolation = "" },
	} {
		t.Run(name, func(t *testing.T) {
			row := owner
			omit(&row)
			require.Error(t, r.CreateOwnership(row))
		})
	}
	require.NoError(t, r.CreateOwnership(owner))
	owner.ID = "another-public"
	require.Error(t, r.CreateOwnership(owner))
}

func TestNativeViewCannotUsePublicOrOrphanKeys(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{RuntimeKind: "docker", AttemptToken: "private", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "private"}
	require.NoError(t, r.CreateOwnership(row))
	native := r.NativeView()
	require.NoError(t, native.SaveCommand(Command{ID: "cmd", SandboxID: "private"}))
	cmd, err := r.FindCommandByID("cmd")
	require.NoError(t, err)
	require.Equal(t, "public", cmd.SandboxID)
	for _, key := range []string{"public", "unknown"} {
		found, err := native.FindByID(key)
		require.NoError(t, err)
		require.Nil(t, found)
		_, _, err = native.FindCommandPage(key, sandbox.CommandPage{Limit: 1})
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		require.ErrorIs(t, native.SaveCommand(Command{ID: "other", SandboxID: key}), sandbox.ErrNotFound)
		require.ErrorIs(t, native.UpdatePorts(key, nil), sandbox.ErrNotFound)
		require.ErrorIs(t, native.DeleteSandbox(key), sandbox.ErrNotFound)
	}
	require.NoError(t, r.Delete("public"))
	_, err = native.FindCommandByID("cmd")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestCreateOwnershipIsInsertOnlyAndDoesNotOverwritePublicHistory(t *testing.T) {
	db := New(t.TempDir() + "/insert-only.db")
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	repo := NewRepository(db)
	original := Sandbox{RuntimeKind: "docker", AttemptToken: "native-first", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "sbx-ownership", NativeID: "native-first", Name: "original", ImageRoot: "sha256:root-old"}
	if err := repo.CreateOwnership(original); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateOwnership(Sandbox{RuntimeKind: "docker", AttemptToken: "native-attacker", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: original.ID, NativeID: "native-attacker", Name: "replacement", ImageRoot: "sha256:new"}); err == nil {
		t.Fatal("insert-only ownership accepted a duplicate public ID")
	}
	row, err := repo.FindByID(original.ID)
	if err != nil || row == nil || row.NativeID != original.NativeID || row.Name != original.Name || row.ImageRoot != original.ImageRoot {
		t.Fatalf("duplicate create changed existing public history: row=%+v err=%v", row, err)
	}
	if err := repo.CreateOwnership(Sandbox{RuntimeKind: "docker", AttemptToken: "native-second", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "sbx-second", NativeID: "native-second", Name: "second"}); err != nil {
		t.Fatal(err)
	}
	if row, err := repo.FindByID("sbx-second"); err != nil || row == nil || row.NativeID != "native-second" {
		t.Fatalf("insert-only create failed: row=%+v err=%v", row, err)
	}
}

func TestRepositoryOperationsPropagateClosedDatabaseErrors(t *testing.T) {
	db := New(":memory:")
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	public, native := NewRepository(db), NewRepository(db).NativeView()
	checks := []struct {
		name string
		call func() error
	}{
		{"native lookup", func() error { _, err := native.FindByNativeID("native"); return err }},
		{"native save resolution", func() error {
			return native.Save(Sandbox{NativeID: "native", RuntimeKind: "docker", AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "native"})
		}},
		{"public lookup", func() error { _, err := public.FindByID("public"); return err }},
		{"native lookup", func() error { _, err := native.FindByID("native"); return err }},
		{"public list", func() error { _, err := public.FindAll(); return err }},
		{"native port update resolution", func() error { return native.UpdatePorts("native", JSONMap{}) }},
		{"name lookup", func() error { _, err := public.NamedOwner("docker", "sandbox"); return err }},
		{"native delete resolution", func() error { return native.Delete("native") }},
		{"native command save resolution", func() error { return native.SaveCommand(Command{ID: "cmd", SandboxID: "native"}) }},
		{"command lookup", func() error { _, err := public.FindCommandByID("cmd"); return err }},
		{"native command list resolution", func() error {
			_, _, err := native.FindCommandPage("native", sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
			return err
		}},
		{"public command list", func() error {
			_, _, err := public.FindCommandPage("public", sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
			return err
		}},
		{"command finish update", func() error { return public.UpdateCommandFinished("cmd", 1, 1) }},
		{"native command delete resolution", func() error { return native.DeleteCommandsBySandbox("native") }},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil {
				t.Fatal("closed database error was suppressed")
			}
		})
	}
}
