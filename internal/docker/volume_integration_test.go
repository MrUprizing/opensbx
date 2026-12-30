//go:build integration

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	moby "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func TestIntegrationDockerManagedVolume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cli, err := moby.New(moby.FromEnv)
	require.NoError(t, err)
	defer cli.Close()
	require.NoError(t, ValidateEndpoint(cli.DaemonHost()))
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	c := &Client{cli: cli, repo: database.NewRepository(db).NativeView()}
	err = c.configureIsolation(ctx, "default")
	if err != nil && os.Getenv("OPENSBX_REQUIRE_DOCKER_INTEGRATION") != "1" {
		t.Skipf("local Docker unavailable: %v", err)
	}
	require.NoError(t, err)
	if !c.startup.Volumes.Enabled {
		t.Skip("managed Docker volumes require runc")
	}
	image := "alpine:latest"
	ok, err := c.ImageExists(ctx, image)
	require.NoError(t, err)
	if !ok {
		image = "busybox:1.36.1"
		ok, err = c.ImageExists(ctx, image)
		require.NoError(t, err)
		if !ok {
			t.Skip("prepare alpine:latest or busybox:1.36.1 in local Docker for the guest lifecycle test")
		}
	}
	unique := func() string {
		var b [16]byte
		rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	var refs []sandbox.VolumeRef
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		defer c.Shutdown(cleanup)
		rows, err := c.repo.FindAll()
		require.NoError(t, err)
		for _, row := range rows {
			require.NoError(t, c.Remove(cleanup, row.NativeID))
		}
		for _, ref := range refs {
			require.NoError(t, c.RemoveVolumeData(cleanup, ref))
			require.ErrorIs(t, c.VerifyVolumeData(cleanup, ref), sandbox.ErrVolumeNotFound)
		}
	}()
	create := func(name string, src *sandbox.VolumeRef) sandbox.VolumeRef {
		t.Helper()
		v := database.Volume{ID: "vol-" + unique(), Token: unique(), Name: name, Runtime: "docker"}
		if src != nil {
			v.ParentID = src.ID
		}
		require.NoError(t, c.repo.ReserveVolume(&v))
		refs = append(refs, v.Ref())
		capacity, err := c.CreateVolumeData(ctx, v.Ref(), src)
		require.NoError(t, err)
		require.Zero(t, capacity)
		require.NoError(t, c.repo.PublishVolume(v))
		return v.Ref()
	}
	launch := func(ref sandbox.VolumeRef, version string) string {
		t.Helper()
		req := fixtureCreateRequest(t, image)
		req.Security.ReadOnly = version != ""
		req.Mounts = []sandbox.ResolvedMount{{
			Ref: ref, Mount: sandbox.Mount{Volume: "data", Destination: "/data", Version: version, ReadOnly: version != ""},
		}}
		result, err := c.Create(ctx, req)
		require.NoError(t, err)
		adoptFixtureCreation(t, ctx, c, result.ID)
		return result.ID
	}
	volume := create("data", nil)
	writer := launch(volume, "")
	require.NoError(t, c.WriteFile(ctx, writer, "/data/marker", "original"))
	result, err := c.execWithStdin(ctx, writer, []string{"sh", "-ec", `
		chmod 751 /data
		chown 123:456 /data/marker
		ln -s marker /data/link
		dd if=/dev/zero of=/data/large bs=1048576 count=8
	`}, nil)
	require.NoError(t, err)
	require.Zero(t, result.exitCode, result.stderr)
	require.NoError(t, c.Stop(ctx, writer))
	var root bytes.Buffer
	_, err = c.ExportRootFS(ctx, writer, &root)
	require.NoError(t, err)
	tr := tar.NewReader(&root)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.NotContains(t, h.Name, "data/marker")
	}
	version := create("frozen", &volume)
	for _, source := range []bool{true, false} {
		_, err := cli.ContainerInspect(ctx, copyName(version, source), moby.ContainerInspectOptions{})
		require.True(t, errdefs.IsNotFound(err))
	}
	_, err = cli.ImageInspect(ctx, copyTag(version))
	require.True(t, errdefs.IsNotFound(err))
	_, err = c.Start(ctx, writer)
	require.NoError(t, err)
	require.NoError(t, c.WriteFile(ctx, writer, "/data/marker", "changed"))
	require.NoError(t, c.Remove(ctx, writer))
	reader := launch(version, "frozen")
	result, err = c.execWithStdin(ctx, reader, []string{"sh", "-ec", `
		test "$(cat /data/link)" = original
		test "$(stat -c '%u:%g' /data/marker)" = 123:456
		test "$(stat -c '%a' /data)" = 751
		test "$(stat -c '%s' /data/large)" = 8388608
	`}, nil)
	require.NoError(t, err)
	require.Zero(t, result.exitCode, result.stderr)
	require.Error(t, c.WriteFile(ctx, reader, "/data/marker", "forbidden"))
}
