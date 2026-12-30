package applecontainer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func diskTestHome(t *testing.T) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", dir)
}

func sparseTestImage(t *testing.T, v volumeConfig, marker byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(v.Source), 0700))
	f, err := os.OpenFile(v.Source, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(v.SizeInBytes))
	var header [100]byte
	binary.LittleEndian.PutUint32(header[4:], uint32(v.SizeInBytes>>12))
	binary.LittleEndian.PutUint32(header[24:], 2)
	binary.LittleEndian.PutUint16(header[56:], 0xef53)
	header[58] = 1
	_, err = f.WriteAt(header[:], 1024)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{marker}, 4096)
	require.NoError(t, err)
}

func TestAppleNativeVolumeAndOfflineVersion(t *testing.T) {
	diskTestHome(t)
	src, dst := fixtureVolume("a").Ref(), fixtureVolume("b").Ref()
	src.SizeMiB, src.CapacityMiB = 0, 0
	dst.SizeMiB, dst.CapacityMiB = 0, 0
	source, target := volumeFixtureConfig(src), volumeFixtureConfig(dst)
	sparseTestImage(t, source, 7)
	sparseTestImage(t, target, 0)
	create := func(ref sandbox.VolumeRef, size string) cliStep {
		return cliStep{argv: fmt.Sprintf("volume create --label io.opensbx.managed=%s --label io.opensbx.volume=%s %s%s",
			ref.Token, ref.ID, size, volumeName(ref))}
	}
	deleteTarget := cliStep{argv: "volume delete " + target.Name}
	both := volumeStep(source, target)
	c, _ := testClient(t, expectCLI(t,
		volumeStep(), create(src, ""), volumeStep(source),
		volumeStep(source), create(dst, "-s 128M "), both, both,
		both, deleteTarget, both,
		both, deleteTarget, volumeStep(source)))
	size, err := c.CreateVolumeData(t.Context(), src, nil)
	require.NoError(t, err)
	require.Equal(t, int64(128), size)
	src.CapacityMiB = size
	capacity, err := c.CreateVolumeData(t.Context(), dst, &src)
	require.NoError(t, err)
	require.Equal(t, size, capacity)
	dst.CapacityMiB = capacity
	// A later writer must not alter the published version.
	f, err := os.OpenFile(source.Source, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{8}, 4096)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = os.Open(target.Source)
	require.NoError(t, err)
	defer f.Close()
	var b [1]byte
	_, err = f.ReadAt(b[:], 4096)
	require.NoError(t, err)
	require.Equal(t, byte(7), b[0])
	require.ErrorIs(t, c.RemoveVolumeData(t.Context(), dst), sandbox.ErrConflict)
	require.NoError(t, c.RemoveVolumeData(t.Context(), dst))
}

func TestAppleVolumeImageRejectsUnsafeOrDirtyDisks(t *testing.T) {
	diskTestHome(t)
	src, dst := volumeFixtureConfig(fixtureVolume("a").Ref()), volumeFixtureConfig(fixtureVolume("b").Ref())
	sparseTestImage(t, src, 7)
	require.ErrorIs(t, cloneVolumeImage(src, src), errVolumeImage)
	require.ErrorIs(t, cloneVolumeImage(src, dst), errVolumeImage)
	require.NoError(t, os.MkdirAll(filepath.Dir(dst.Source), 0700))
	require.NoError(t, os.Symlink(src.Source, dst.Source))
	require.ErrorIs(t, checkVolumeImage(dst), errVolumeImage)
	require.NoError(t, os.Remove(dst.Source))
	require.NoError(t, os.Link(src.Source, dst.Source))
	require.ErrorIs(t, checkVolumeImage(dst), errVolumeImage)
	require.NoError(t, os.Remove(dst.Source))
	sparseTestImage(t, dst, 0)
	// A valid disk under a different name cannot replace the expected target.
	other := dst
	other.Source = filepath.Join(filepath.Dir(dst.Source), "other.img")
	sparseTestImage(t, other, 0)
	require.ErrorIs(t, cloneVolumeImage(src, other), errVolumeImage)
	require.NoFileExists(t, filepath.Join(filepath.Dir(dst.Source), ".opensbx-version"))
	// The formatter can report a smaller capacity than the actual file.
	require.NoError(t, os.Truncate(dst.Source, dst.SizeInBytes*2))
	require.ErrorIs(t, checkVolumeImage(dst), errVolumeImage)
	require.NoError(t, os.Truncate(dst.Source, dst.SizeInBytes))
	f, err := os.OpenFile(src.Source, os.O_WRONLY, 0)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteAt([]byte{0}, 1024+58)
	require.NoError(t, err)
	require.NoError(t, checkVolumeImage(src))
	require.ErrorIs(t, cloneVolumeImage(src, dst), errVolumeImage)
	_, err = f.WriteAt([]byte{0}, 1024+56)
	require.NoError(t, err)
	require.ErrorIs(t, checkVolumeImage(src), errVolumeImage)
}

func TestAppleVersionAbortsOnDiskDriftOrUnconfirmedCopy(t *testing.T) {
	diskTestHome(t)
	src, dst := fixtureVolume("a").Ref(), fixtureVolume("b").Ref()
	source, target := volumeFixtureConfig(src), volumeFixtureConfig(dst)
	sparseTestImage(t, source, 7)
	sparseTestImage(t, target, 0)
	create := cliStep{argv: "volume create --label io.opensbx.managed=" + dst.Token + " --label io.opensbx.volume=" + dst.ID + " -s 128M " + volumeName(dst)}
	both := volumeStep(source, target)
	c, _ := testClient(t, expectCLI(t, both, volumeStep(source), volumeStep(source), create, volumeStep(target),
		volumeStep(source), create, both, volumeStep(source),
		volumeStep(source), create, both, both))
	require.NoError(t, c.verifyVolumes(t.Context(), []sandbox.ResolvedMount{{Ref: src}, {Ref: dst}}))
	larger := dst
	larger.SizeMiB, larger.CapacityMiB = 256, 256
	_, err := c.CreateVolumeData(t.Context(), larger, &src)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = c.CreateVolumeData(t.Context(), dst, &src)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	_, err = c.CreateVolumeData(t.Context(), dst, &src)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	// Never overwrite another file in the destination directory.
	existing := filepath.Join(filepath.Dir(target.Source), ".opensbx-version")
	require.NoError(t, os.WriteFile(existing, []byte("existing"), 0600))
	_, err = c.CreateVolumeData(t.Context(), dst, &src)
	require.Error(t, err)
	data, err := os.ReadFile(existing)
	require.NoError(t, err)
	require.Equal(t, "existing", string(data))
	require.NoError(t, os.Remove(target.Source))
	require.ErrorIs(t, c.VerifyVolumeData(t.Context(), dst), errVolumeImage)
}

func TestAppleDeletePropagatesNativeAndConfirmationFailures(t *testing.T) {
	diskTestHome(t)
	ref := fixtureVolume("a").Ref()
	config := volumeFixtureConfig(ref)
	sparseTestImage(t, config, 0)
	argv := "volume delete " + config.Name
	unavailable := errors.New("unavailable")
	c, _ := testClient(t, expectCLI(t,
		volumeStep(config), cliStep{argv: argv, err: unavailable},
		volumeStep(config), cliStep{argv: argv}, cliStep{argv: volumeStep().argv, err: unavailable}))
	require.Error(t, c.RemoveVolumeData(t.Context(), ref))
	require.Error(t, c.RemoveVolumeData(t.Context(), ref))
}
