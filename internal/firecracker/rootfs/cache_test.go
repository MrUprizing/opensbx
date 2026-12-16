//go:build linux

package rootfs

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"

	"opensbx/internal/firecracker/probe"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

func fakeVM(t *testing.T, export []byte) host {
	t.Helper()
	h := localHost()
	h.euid = func() int { return 1000 }
	h.checkKit = func() error { return nil }
	h.run = func(cmd *exec.Cmd) error {
		if cmd.Args[0] == "mke2fs" {
			require.Nil(t, export)
			require.Equal(t, "--", cmd.Args[len(cmd.Args)-2])
			disk, err := os.OpenFile(cmd.Args[len(cmd.Args)-1], os.O_WRONLY, 0)
			require.NoError(t, err)
			defer disk.Close()
			_, err = disk.WriteAt([]byte{0x53, 0xef}, 1080)
			return err
		}
		require.Len(t, cmd.Args, 3)
		require.Equal(t, []string{probe.Helper, "convert"}, cmd.Args[:2])
		require.Equal(t, []string{}, cmd.Env)
		require.Equal(t, syscall.SIGKILL, cmd.SysProcAttr.Pdeathsig)
		raw, err := os.ReadFile(cmd.Args[2])
		require.NoError(t, err)
		var vm struct {
			Boot   map[string]string `json:"boot-source"`
			Drives []struct {
				ID       string `json:"drive_id"`
				Path     string `json:"path_on_host"`
				ReadOnly bool   `json:"is_read_only"`
			} `json:"drives"`
		}
		require.NoError(t, json.Unmarshal(raw, &vm))
		require.Len(t, vm.Drives, 3)
		require.Equal(t, "fs", vm.Drives[0].ID)
		require.Equal(t, "tar", vm.Drives[1].ID)
		require.Equal(t, "result", vm.Drives[2].ID)
		require.False(t, vm.Drives[0].ReadOnly)
		require.Equal(t, export == nil, vm.Drives[1].ReadOnly)
		require.False(t, vm.Drives[2].ReadOnly)
		if export != nil {
			require.Contains(t, vm.Boot["boot_args"], "opensbx.export")
			require.NoError(t, os.WriteFile(vm.Drives[0].Path, []byte("replay"), 0600))
			require.NoError(t, os.WriteFile(vm.Drives[1].Path, export, 0600))
		} else {
			require.Contains(t, vm.Boot["boot_args"], "opensbx.import")
			data, err := os.ReadFile(vm.Drives[1].Path)
			require.NoError(t, err)
			root, err := tar.NewReader(bytes.NewReader(data)).Next()
			require.NoError(t, err)
			require.Equal(t, ".", root.Name)
		}
		return os.WriteFile(vm.Drives[2].Path, []byte(fmt.Sprintf("ok %d\n%064d", len(export), 0)), 0600)
	}
	return h
}

func snapshot(t *testing.T) (sandbox.Image, []byte) {
	t.Helper()
	b := archive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0755},
		tar.Header{Name: "./hello", Typeflag: tar.TypeReg, Size: 47, Uid: 1234, Gid: 2345, Mode: 0755})
	cfg := &v1.ConfigFile{OS: "linux", Architecture: "amd64", Config: v1.Config{Cmd: []string{"/hello"}}}
	dir := t.TempDir()
	id, err := images.WriteSnapshot(t.Context(), dir, cfg, bytes.NewReader(b))
	require.NoError(t, err)
	img, _, err := images.SnapshotImage(t.Context(), dir, id, sandbox.Platform{OS: "linux", Architecture: "amd64"})
	require.NoError(t, err)
	return img, b
}

func noBoot(*os.File) error { return nil }

func TestMaterializeAndCloneBindSourceAndPrivateBytes(t *testing.T) {
	h := fakeVM(t, nil)
	img, _ := snapshot(t)
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "cache")
	ref, err := h.materialize(ctx, dir, img)
	require.NoError(t, err)
	require.NotContains(t, ref, "/")
	h.run = func(*exec.Cmd) error { return fmt.Errorf("unexpected cache rebuild") }

	other := img
	other.Validate = func(context.Context) error { return io.ErrUnexpectedEOF }
	_, err = Materialize(ctx, dir, other)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	other = img
	other.ConfigDigest = img.RootDigest
	_, err = Materialize(ctx, dir, other)
	require.ErrorContains(t, err, "identity")
	other = img
	other.Platform.Architecture = "arm64"
	_, err = Materialize(ctx, dir, other)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)

	dest := filepath.Join(t.TempDir(), "private.ext4")
	_, err = Clone(ctx, dir, ref, dest, func(*os.File) error { return io.ErrClosedPipe })
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.NoFileExists(t, dest)
	entries, err := os.ReadDir(filepath.Dir(dest))
	require.NoError(t, err)
	require.Empty(t, entries)
	_, err = Clone(ctx, dir, ref, dest, func(f *os.File) error {
		if err := os.Rename(f.Name(), f.Name()+".moved"); err != nil {
			return err
		}
		return os.WriteFile(f.Name(), []byte("replacement"), 0600)
	})
	require.ErrorContains(t, err, "identity changed")
	require.NoError(t, os.Remove(dest))
	var pinned *os.File
	clone, err := Clone(ctx, dir, ref, dest, func(f *os.File) error {
		pinned = f
		return nil
	})
	require.NoError(t, err)
	require.Same(t, pinned, clone.File)
	require.Equal(t, []string{"/hello"}, clone.Config.Cmd)
	verified, err := clone.File.Stat()
	require.NoError(t, err)
	require.NoError(t, clone.File.Close())
	info, err := os.Stat(dest)
	require.NoError(t, err)
	require.True(t, os.SameFile(verified, info), "the jail must pin the inode that passed verification")
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, os.WriteFile(dest, []byte("private mutation"), 0600))
	again, err := h.materialize(ctx, dir, img)
	require.NoError(t, err)
	require.Equal(t, ref, again)
	_, err = Clone(ctx, dir, ref, dest, noBoot)
	require.ErrorIs(t, err, os.ErrExist)
	b, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, "private mutation", string(b))
	_, err = Clone(ctx, dir, "../"+ref, dest, noBoot)
	require.Error(t, err)

	id, proof, _ := strings.Cut(ref, ".")
	entry := filepath.Join(dir, id)
	private := filepath.Join(t.TempDir(), "never-published")
	_, err = Clone(ctx, dir, id+"."+strings.Repeat("0", 64), private, noBoot)
	require.ErrorContains(t, err, "stale")
	config := filepath.Join(entry, configFile)
	raw, err := os.ReadFile(config)
	require.NoError(t, err)
	replace(t, config, bytes.ReplaceAll(raw, []byte("hello"), []byte("other")))
	_, err = Materialize(ctx, dir, img)
	require.ErrorContains(t, err, "configuration")
	_, err = Clone(ctx, dir, ref, private, noBoot)
	require.ErrorContains(t, err, "proof")
	require.NoFileExists(t, private)
	replace(t, config, raw)

	// Keep the file length, mode and superblock intact. Neither hit nor
	// clone may accept a changed byte at the end of the native artifact.
	disk := filepath.Join(entry, diskFile)
	require.NoError(t, os.Chmod(disk, 0600))
	f, err := os.OpenFile(disk, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{1}, info.Size()-1)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(disk, 0400))
	_, err = Materialize(ctx, dir, img)
	require.ErrorContains(t, err, "proof")
	_, err = Clone(ctx, dir, ref, private, noBoot)
	require.ErrorContains(t, err, "proof")
	require.NoFileExists(t, private)
	replace(t, filepath.Join(entry, proofFile), bytes.Repeat([]byte("0"), 64))
	_, err = Materialize(ctx, dir, img)
	require.ErrorContains(t, err, "proof")
	_, err = Clone(ctx, dir, ref, private, noBoot)
	require.ErrorContains(t, err, "stale")
	replace(t, filepath.Join(entry, proofFile), []byte(proof))
	require.NoError(t, os.Remove(disk))
	require.NoError(t, os.Symlink(dest, disk))
	_, err = Clone(ctx, dir, ref, private, noBoot)
	require.ErrorContains(t, err, "cache file")
	require.NoFileExists(t, private)
}

func TestSealBindsSparseDataAcrossStripes(t *testing.T) {
	const chunk = 128 << 10
	const size = 33*chunk + 4096
	disk, err := os.CreateTemp(t.TempDir(), "sparse")
	require.NoError(t, err)
	defer disk.Close()
	require.NoError(t, disk.Truncate(size))
	proof := func() string {
		t.Helper()
		sum, err := seal(t.Context(), []byte("key"), "id", nil, disk)
		require.NoError(t, err)
		return sum
	}
	empty := proof()
	seen := map[string]bool{empty: true}
	// Moving identical data across a chunk boundary, within a stripe,
	// past a long hole or into a partial final chunk must change the proof.
	for _, off := range []int64{0, chunk - 1, chunk, 2 * chunk, 3 * chunk, 4 * chunk, 31 * chunk, size - 1} {
		_, err := disk.WriteAt([]byte{1}, off)
		require.NoError(t, err)
		sum := proof()
		require.False(t, seen[sum], "unbound offset %d", off)
		seen[sum] = true
		_, err = disk.WriteAt([]byte{0}, off)
		require.NoError(t, err)
	}
	require.Equal(t, empty, proof(), "allocated zeroes must authenticate like holes")
}

func TestCacheKeyConcurrentInitializationAndRejection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.Mkdir(dir, 0700))
	type result struct {
		key []byte
		err error
	}
	results := make(chan result, 8)
	for range cap(results) {
		go func() {
			key, err := localHost().cacheKey(dir, true)
			results <- result{key, err}
		}()
	}
	first := <-results
	require.NoError(t, first.err)
	for range cap(results) - 1 {
		r := <-results
		require.NoError(t, r.err)
		require.Equal(t, first.key, r.key)
	}
	replace(t, filepath.Join(dir, keyFile), []byte("short"))
	_, err := localHost().cacheKey(dir, true)
	require.ErrorContains(t, err, "cache key")
	require.NoError(t, os.Chmod(dir, 0755))
	_, err = localHost().cacheKey(dir, true)
	require.ErrorContains(t, err, "private directory")
}

func replace(t *testing.T, name string, data []byte) {
	t.Helper()
	require.NoError(t, os.Remove(name))
	require.NoError(t, os.WriteFile(name, data, 0400))
}

func TestFailedAndCanceledBuildsLeaveNoEntry(t *testing.T) {
	h := fakeVM(t, nil)
	h.run = func(*exec.Cmd) error { return io.ErrClosedPipe }
	dir := filepath.Join(t.TempDir(), "cache")
	img, _ := snapshot(t)
	_, err := h.materialize(t.Context(), dir, img)
	require.ErrorContains(t, err, "mke2fs")
	require.ErrorIs(t, err, io.ErrClosedPipe)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, keyFile, files[0].Name())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Materialize(ctx, dir, img)
	require.ErrorIs(t, err, context.Canceled)
	_, err = Clone(ctx, dir, "", "", noBoot)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, Export(ctx, "", nil), context.Canceled)
}

func TestExportUsesDisposableCopyAndPropagatesFailures(t *testing.T) {
	_, b := snapshot(t)
	disk := filepath.Join(t.TempDir(), "disk with spaces")
	original := bytes.Repeat([]byte("d"), 4096)
	require.NoError(t, os.WriteFile(disk, original, 0600))
	h := fakeVM(t, b)
	var out bytes.Buffer
	require.NoError(t, h.export(t.Context(), disk, &out))
	require.Equal(t, b, out.Bytes())
	after, err := os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, original, after)
	require.ErrorIs(t, h.export(t.Context(), disk, failWrite{}), io.ErrClosedPipe)
	h.run = func(*exec.Cmd) error { return nil }
	require.ErrorContains(t, h.export(t.Context(), disk, io.Discard), "did not complete")
	h.run = func(*exec.Cmd) error { return io.ErrUnexpectedEOF }
	require.ErrorIs(t, h.export(t.Context(), disk, io.Discard), io.ErrUnexpectedEOF)
	link := disk + ".link"
	require.NoError(t, os.Symlink(disk, link))
	require.Error(t, Export(t.Context(), link, io.Discard))
}

type failWrite struct{}

func (failWrite) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// Opt in on a Linux host with KVM, Firecracker, the converter initramfs and
// e2fsprogs. Only inspect a freshly built test fixture through debugfs.
func TestLinuxFormatter(t *testing.T) {
	if os.Getenv("OPENSBX_TEST_MKE2FS") != "1" {
		t.Skip("requires OPENSBX_TEST_MKE2FS=1 on Linux")
	}
	img := image(t,
		archive(t, tar.Header{Name: "etc/removed", Size: 5}, tar.Header{Name: "hello", Size: 3}),
		archive(t,
			tar.Header{Name: "./etc/.wh.removed"},
			tar.Header{Name: "./hello", Size: 47, Uid: 1234, Gid: 2345, Mode: 0755},
			tar.Header{Name: "linked", Typeflag: tar.TypeLink, Linkname: "hello"},
			tar.Header{Name: "symlink", Typeflag: tar.TypeSymlink, Linkname: "/hello"},
			tar.Header{Name: "etc/blob", Size: 512<<10 + 15, Mode: 0644},
		))
	dir := filepath.Join(t.TempDir(), "cache")
	start := time.Now()
	ref, err := Materialize(t.Context(), dir, img)
	require.NoError(t, err)
	t.Logf("uid=%d materialize=%s", os.Geteuid(), time.Since(start))
	start = time.Now()
	again, err := Materialize(t.Context(), dir, img)
	require.NoError(t, err)
	require.Equal(t, ref, again)
	t.Logf("hit=%s", time.Since(start))
	start = time.Now()
	dest := filepath.Join(t.TempDir(), "test.ext4")
	clone, err := Clone(t.Context(), dir, ref, dest, noBoot)
	require.NoError(t, err)
	require.NoError(t, clone.File.Close())
	t.Logf("clone=%s", time.Since(start))
	out, err := exec.CommandContext(t.Context(), "debugfs", "-R", "cat /hello", dest).Output()
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("x", 47), string(out))
	stat, err := exec.CommandContext(t.Context(), "debugfs", "-R", "stat /hello", dest).Output()
	require.NoError(t, err)
	require.Regexp(t, `User:\s+1234\s+Group:\s+2345`, string(stat))
	require.Regexp(t, `Links:\s+2`, string(stat))
	start = time.Now()
	var outTar bytes.Buffer
	require.NoError(t, Export(t.Context(), dest, &outTar))
	t.Logf("export=%s tar=%d", time.Since(start), outTar.Len())
	tr := tar.NewReader(bytes.NewReader(outTar.Bytes()))
	entries := map[string]*tar.Header{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		entries[strings.TrimPrefix(h.Name, "./")] = h
	}
	require.NotContains(t, entries, "etc/removed")
	require.Contains(t, entries, "symlink")
	require.Equal(t, "/hello", entries["symlink"].Linkname)
	require.Contains(t, entries, "etc/blob")
	require.Equal(t, int64(512<<10+15), entries["etc/blob"].Size)
	base, err := img.Content.ConfigFile()
	require.NoError(t, err)
	store := t.TempDir()
	id, err := images.WriteSnapshot(t.Context(), store, base, &outTar)
	require.NoError(t, err)
	restored, _, err := images.SnapshotImage(t.Context(), store, id, img.Platform)
	require.NoError(t, err)
	ref, err = Materialize(t.Context(), dir, restored)
	require.NoError(t, err)
	dest = filepath.Join(t.TempDir(), "restored.ext4")
	clone, err = Clone(t.Context(), dir, ref, dest, noBoot)
	require.NoError(t, err)
	require.NoError(t, clone.File.Close())
	out, err = exec.CommandContext(t.Context(), "debugfs", "-R", "cat /hello", dest).Output()
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("x", 47), string(out))
	stat, err = exec.CommandContext(t.Context(), "debugfs", "-R", "stat /linked", dest).Output()
	require.NoError(t, err)
	require.Regexp(t, `User:\s+1234\s+Group:\s+2345`, string(stat))
	require.Regexp(t, `Links:\s+2`, string(stat))
}
