//go:build appleintegration && darwin

package applecontainer

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"path"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

// Use only an already-local Linux/arm64 image with /bin/sh, cat and sleep.
func TestAppleManagedVolumeIntegration(t *testing.T) {
	image := os.Getenv("OPENSBX_APPLE_VOLUME_TEST_IMAGE")
	if os.Getenv("OPENSBX_APPLE_INTEGRATION") != "1" || image == "" {
		t.Skip("set OPENSBX_APPLE_INTEGRATION=1 and OPENSBX_APPLE_VOLUME_TEST_IMAGE")
	}
	ctx := t.Context()
	runner, err := Resolve(ctx)
	require.NoError(t, err)
	c, repo := testClient(t, runner)
	caps, err := c.Capabilities(ctx)
	require.NoError(t, err)
	require.True(t, caps.Volumes.Versions)
	newID := func(prefix string) string {
		id, err := randomID(prefix)
		require.NoError(t, err)
		return id
	}
	create := func(name string, quota int64, src *sandbox.VolumeRef) sandbox.VolumeRef {
		t.Helper()
		v := database.Volume{ID: newID("vol-"), Token: newID(""), Name: name, Runtime: "container", SizeMiB: quota}
		if src != nil {
			v.ParentID, v.CapacityMiB = src.ID, src.CapacityMiB
		}
		require.NoError(t, repo.ReserveVolume(&v))
		t.Cleanup(func() {
			if err := c.RemoveVolumeData(context.Background(), v.Ref()); err != nil {
				t.Errorf("clean up %s: %v", v.ID, err)
			}
		})
		size, err := c.CreateVolumeData(ctx, v.Ref(), src)
		require.NoError(t, err)
		require.Positive(t, size)
		if quota > 0 {
			require.Equal(t, quota, size)
		}
		v.CapacityMiB = size
		require.NoError(t, repo.PublishVolume(v))
		return v.Ref()
	}
	launch := func(ref sandbox.VolumeRef, version string) string {
		t.Helper()
		req := appleCreateRequest(image)
		req.PublicID = newID("sbx-")
		req.Resources = &runtimeio.ResourceLimits{CPUs: 1, Memory: 256}
		req.Security.Network, req.Security.TmpMiB = "none", 32
		req.Security.ReadOnly = version != ""
		req.Mounts = []sandbox.ResolvedMount{{Ref: ref, Mount: sandbox.Mount{
			Volume: "data", Version: version, Destination: "/data", ReadOnly: version != "",
		}}}
		result, err := c.Create(ctx, req)
		require.NoError(t, err)
		t.Cleanup(func() {
			if err := c.Remove(context.Background(), result.ID); err != nil {
				t.Errorf("clean up %s: %v", result.ID, err)
			}
		})
		row, err := repo.FindByID(req.PublicID)
		require.NoError(t, err)
		require.NoError(t, c.AdoptCreation(ctx, *row))
		return result.ID
	}
	run := func(id, command string) string {
		t.Helper()
		out, err := c.run(ctx, nil, "exec", id, "/bin/sh", "-c", command)
		require.NoError(t, err)
		return string(out)
	}
	unbounded := create("default", 0, nil)
	require.Equal(t, unbounded.CapacityMiB, create("empty", 0, &unbounded).CapacityMiB)
	parent := create("data", 128, nil)
	writer := launch(parent, "")
	run(writer, "echo before >/data/check")
	require.NoError(t, c.Stop(ctx, writer))
	root, err := os.CreateTemp(t.TempDir(), "root-*.tar")
	require.NoError(t, err)
	defer root.Close()
	_, err = c.ExportRootFS(ctx, writer, root)
	require.NoError(t, err)
	_, err = root.Seek(0, io.SeekStart)
	require.NoError(t, err)
	tr := tar.NewReader(root)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.NotEqual(t, "/data/check", path.Join("/", h.Name))
	}
	version := create("initial", 128, &parent)
	_, err = c.Start(ctx, writer)
	require.NoError(t, err)
	run(writer, "echo after >/data/check")
	for _, reader := range []string{launch(version, "initial"), launch(version, "initial")} {
		require.Equal(t, "before\n", run(reader, "if echo bad >/data/check; then exit 1; fi; cat /data/check"))
	}
	require.Equal(t, "after\n", run(writer, "cat /data/check"))
}
