package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func isolatedFileScriptRunner(t *testing.T, id, root string) *synchronizedRunner {
	t.Helper()
	r := &synchronizedRunner{t: t}
	r.run = func(_ context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, listJSON(id, "running", "[]"))
			return nil
		case len(args) == 8 && args[0] == "exec" && args[1] == "--interactive" && args[2] == id && args[3] == "/bin/sh" && args[4] == "-c" && args[6] == "opensbx-file":
			path := args[7]
			if filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
				return fmt.Errorf("test runner rejected non-relative path %q", path)
			}
			resolved := filepath.Clean(filepath.Join(root, path))
			rel, err := filepath.Rel(root, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("test runner refused path outside TempDir: %q", path)
			}
			allowed := map[string]bool{
				runtimeio.FilePath + runtimeio.MakeParentsScript + ` && cat > "$1"`: true,
				runtimeio.FilePath + runtimeio.ReadFileScript:                       true,
				runtimeio.FilePath + runtimeio.ListDirScript:                        true,
				`case "$1" in /*) ;; *) set -- "./$1";; esac; exec rm -rf -- "$1"`:  true,
			}
			if !allowed[args[5]] {
				return fmt.Errorf("test runner refuses unknown guest script %q", args[5])
			}
			cmd := exec.Command("/bin/sh", "-c", args[5], args[6], path)
			cmd.Dir = root
			cmd.Stdin = in
			cmd.Stdout = out
			cmd.Stderr = stderr
			return cmd.Run()
		default:
			return fmt.Errorf("test runner rejects argv outside file API: %#v", args)
		}
	}
	return r
}

func TestGuestFileTypeAndMissingPathErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX guest shell")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "entry"), []byte("text"), 0600))
	require.NoError(t, os.Symlink("entry", filepath.Join(dir, "link")))
	c, repo := testClient(t, isolatedFileScriptRunner(t, fixtureID, dir))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	ctx := t.Context()
	for _, path := range []string{"absent", "missing/parent/file", "-missing"} {
		_, err := c.ReadFile(ctx, fixtureID, path)
		require.ErrorIs(t, err, sandbox.ErrPathNotFound)
		_, err = c.ListDir(ctx, fixtureID, path)
		require.ErrorIs(t, err, sandbox.ErrPathNotFound)
	}
	_, err := c.ReadFile(ctx, fixtureID, ".")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = c.ListDir(ctx, fixtureID, "entry")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.ErrorIs(t, c.WriteFile(ctx, fixtureID, "entry/", "bad"), sandbox.ErrInvalidInput)
	require.ErrorIs(t, c.WriteFile(ctx, fixtureID, ".", "bad"), sandbox.ErrInvalidInput)
	for _, path := range []string{"entry/child", "link/sub/child"} {
		_, err := c.ReadFile(ctx, fixtureID, path)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
		require.ErrorIs(t, c.WriteFile(ctx, fixtureID, path, "bad"), sandbox.ErrInvalidInput)
	}
	got, err := c.ReadFile(ctx, fixtureID, "link")
	require.NoError(t, err)
	require.Equal(t, "text", got)
}

func TestFileOperationScriptsCreateParentsAndTreatPathsAsLiteralArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated guest-script fixture executes POSIX /bin/sh")
	}
	id := "opensbx-ffffffffffffffffffffffffffffffff"
	root := t.TempDir()
	r := isolatedFileScriptRunner(t, id, root)
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	relative := "nested/space/-literal; $(touch shell-injected)"
	want := "created parents safely"
	if err := c.WriteFile(context.Background(), id, relative, want); err != nil {
		t.Fatalf("WriteFile nested path should create parent directories: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, relative)); err != nil || string(got) != want {
		t.Fatalf("literal relative file = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "shell-injected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("guest path was interpreted as shell source inside the isolated TempDir: %v", err)
	}
	read, err := c.ReadFile(context.Background(), id, relative)
	if err != nil || read != want {
		t.Fatalf("ReadFile literal relative path = %q, %v", read, err)
	}
	leadingDash := "-leading dash; name"
	if err := c.WriteFile(context.Background(), id, leadingDash, "dash-safe"); err != nil {
		t.Fatalf("WriteFile leading dash path: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, leadingDash)); err != nil || string(got) != "dash-safe" {
		t.Fatalf("leading dash file = %q, %v", got, err)
	}
	path := "trailing\n/file"
	if err := c.WriteFile(t.Context(), id, path, want); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(got) != want {
		t.Fatalf("file under newline-terminated directory = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "trailing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("write created a directory with a truncated name")
	}
	if err := c.WriteFile(t.Context(), id, "missing/", want); err == nil {
		t.Fatal("write accepted a directory path")
	}
	if _, err := os.Stat(filepath.Join(root, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("write created the directory instead of rejecting the path")
	}
}

func TestDeleteFileRecursivelyRemovesNestedTreeAndTreatsAbsenceAsSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated guest-script fixture executes POSIX /bin/sh")
	}
	id := "opensbx-ffffffffffffffffffffffffffffffff"
	root := t.TempDir()
	deleteTree := "nested delete/tree"
	if err := os.MkdirAll(filepath.Join(root, deleteTree, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, deleteTree, "child", "entry"), []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	r := isolatedFileScriptRunner(t, id, root)
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteFile(context.Background(), id, deleteTree); err != nil {
		t.Fatalf("DeleteFile should recursively remove the requested nonempty directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, deleteTree)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted directory still exists or has unexpected error: %v", err)
	}
	if err := c.DeleteFile(context.Background(), id, deleteTree); err != nil {
		t.Fatalf("DeleteFile of an already absent path should succeed: %v", err)
	}
}

func TestDeleteFileOfAlreadyAbsentPathIsSuccessful(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated guest-script fixture executes POSIX /bin/sh")
	}
	const id = "opensbx-ffffffffffffffffffffffffffffffff"
	root := t.TempDir()
	r := isolatedFileScriptRunner(t, id, root)
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	err := c.DeleteFile(context.Background(), id, "missing parent/missing file")
	if err != nil {
		t.Fatalf("DeleteFile of an absent path should be idempotent: %v", err)
	}
}
