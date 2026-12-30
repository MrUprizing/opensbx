package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

func fixtureVolume(digit string) database.Volume {
	return database.Volume{
		ID: "vol-" + strings.Repeat(digit, 32), Token: strings.Repeat("d", 32),
		Name: "data" + digit, Runtime: "container", SizeMiB: 128, CapacityMiB: 128,
	}
}

func volumeFixtureConfig(ref sandbox.VolumeRef) volumeConfig {
	return volumeConfig{
		Name: volumeName(ref), Driver: "local", Format: "ext4", Source: volumePath(ref),
		Labels: map[string]string{ownerLabel: ref.Token, volumeLabel: ref.ID}, SizeInBytes: 128 << 20,
	}
}

func volumeStep(configs ...volumeConfig) cliStep {
	rows := make([]map[string]any, len(configs))
	for i, v := range configs {
		rows[i] = map[string]any{"id": v.Name, "configuration": v}
	}
	b, _ := json.Marshal(rows)
	return cliStep{argv: "volume list --format json", output: string(b)}
}

func TestAppleVolumeRejectsUnsupportedSizesWithoutStrandingCleanup(t *testing.T) {
	for _, size := range []int64{1, 127, 1 << 24, 1 << 60} {
		ref := fixtureVolume("a").Ref()
		ref.SizeMiB, ref.CapacityMiB = size, 0
		c, _ := testClient(t, expectCLI(t, volumeStep()))
		_, err := c.CreateVolumeData(t.Context(), ref, nil)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
		require.NoError(t, c.RemoveVolumeData(t.Context(), ref))
	}
}

func TestAppleVolumeDeletionRequiresExactOwnershipAndInventory(t *testing.T) {
	ref := fixtureVolume("a").Ref()
	config := volumeFixtureConfig(ref)
	for name, change := range map[string]func(*volumeConfig){
		"foreign":   func(v *volumeConfig) { v.Labels[ownerLabel] = "other" },
		"wrong ID":  func(v *volumeConfig) { delete(v.Labels, volumeLabel) },
		"format":    func(v *volumeConfig) { v.Format = "raw" },
		"driver":    func(v *volumeConfig) { v.Driver = "bind" },
		"path":      func(v *volumeConfig) { v.Source = "/other/" + v.Name + "/volume.img" },
		"quota":     func(v *volumeConfig) { v.SizeInBytes *= 2 },
		"alignment": func(v *volumeConfig) { v.SizeInBytes++ },
	} {
		t.Run(name, func(t *testing.T) {
			drift := volumeFixtureConfig(ref)
			change(&drift)
			c, _ := testClient(t, expectCLI(t, volumeStep(drift)))
			err := c.RemoveVolumeData(t.Context(), ref)
			require.ErrorIs(t, err, sandbox.ErrConflict)
			require.NotContains(t, err.Error(), ref.Token)
			require.NotContains(t, err.Error(), drift.Source)
		})
	}
	for _, step := range []cliStep{
		{argv: volumeStep().argv, err: errors.New("unavailable")},
		{argv: volumeStep().argv, output: "null"},
		{argv: volumeStep().argv, output: `[{"id":"other","configuration":{"name":"different"}}]`},
		volumeStep(config, config),
	} {
		c, _ := testClient(t, expectCLI(t, step))
		require.Error(t, c.RemoveVolumeData(t.Context(), ref))
	}
	c, _ := testClient(t, expectCLI(t, volumeStep(config), volumeStep()))
	_, err := c.CreateVolumeData(t.Context(), ref, nil)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.ErrorIs(t, c.VerifyVolumeData(t.Context(), ref), sandbox.ErrVolumeNotFound)
}

func TestAppleVolumeCreationNeverAdoptsMissingOrForeignStorage(t *testing.T) {
	src, dst := fixtureVolume("a").Ref(), fixtureVolume("b").Ref()
	failure := cliStep{argv: volumeStep().argv, err: errors.New("inventory unavailable")}
	create := cliStep{argv: "volume create --label io.opensbx.managed=" + dst.Token + " --label io.opensbx.volume=" + dst.ID + " -s 128M " + volumeName(dst)}
	failedCreate := create
	failedCreate.err = errors.New("ambiguous create")
	foreign := volumeFixtureConfig(dst)
	delete(foreign.Labels, ownerLabel)
	for _, steps := range [][]cliStep{
		{failure}, {volumeStep(), failedCreate}, {volumeStep(), create, failure},
		{volumeStep(), create, volumeStep()}, {volumeStep(), create, volumeStep(foreign)},
	} {
		c, _ := testClient(t, expectCLI(t, steps...))
		size, err := c.CreateVolumeData(t.Context(), dst, nil)
		require.Zero(t, size)
		require.Error(t, err)
	}
	c, _ := testClient(t, expectCLI(t, volumeStep(), failure, failure, volumeStep()))
	_, err := c.CreateVolumeData(t.Context(), dst, &src)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	require.Error(t, c.VerifyVolumeData(t.Context(), src))
	require.Error(t, c.verifyVolumes(t.Context(), []sandbox.ResolvedMount{{Ref: src}}))
	src.ID = "../other"
	require.ErrorIs(t, c.RemoveVolumeData(t.Context(), src), sandbox.ErrInvalidInput)
}

func TestAppleMountsRequireExactNamedDisksAndReadOnlyOptions(t *testing.T) {
	p := sandbox.SecurityPolicy{TmpMiB: 32}
	writer, reader := fixtureVolume("a").Ref(), fixtureVolume("b").Ref()
	mounts := []sandbox.ResolvedMount{
		{Ref: writer, Mount: sandbox.Mount{Volume: "data", Destination: "/work"}},
		{Ref: reader, Mount: sandbox.Mount{Volume: "data", Version: "v1", ReadOnly: true, Destination: "/old"}},
	}
	args, err := mountArgs(mounts, p)
	require.NoError(t, err)
	require.Equal(t, []string{
		"--mount", "type=volume,source=" + volumeName(writer) + ",target=/work",
		"--mount", "type=volume,source=" + volumeName(reader) + ",target=/old,readonly",
	}, args)
	disk := func(ref sandbox.VolumeRef, destination string, opts []string) nativeMount {
		return nativeMount{Source: volumePath(ref), Destination: destination, Options: opts,
			Type: map[string]json.RawMessage{"volume": json.RawMessage(`{"name":"` + volumeName(ref) + `","format":"ext4"}`)}}
	}
	tmp := nativeMount{Source: "tmpfs", Destination: "/tmp", Options: tmpOptions(32), Type: map[string]json.RawMessage{"tmpfs": json.RawMessage(`{}`)}}
	r, w := disk(reader, "/old", []string{"ro"}), disk(writer, "/work", []string{})
	require.NoError(t, verifyMounts([]nativeMount{r, tmp, w}, mounts, p))
	for _, actual := range [][]nativeMount{
		{r, w}, {r, tmp}, {r, tmp, w, w}, {r, tmp, w, disk(writer, "/extra", nil)},
		{disk(reader, "/old", []string{}), tmp, w}, {disk(reader, "/old", []string{"ro", "rw"}), tmp, w},
		{disk(writer, "/old", []string{"ro"}), tmp, w}, {r, tmp, disk(writer, "/wrong", []string{})},
		{r, tmp, disk(writer, "/work", []string{"ro"})}, {r, tmp, disk(writer, "/work", nil)},
		{r, tmp, {Source: volumePath(writer), Destination: "/work", Type: map[string]json.RawMessage{"bind": json.RawMessage(`{}`)}}},
	} {
		require.ErrorIs(t, verifyMounts(actual, mounts, p), sandbox.ErrUnsupported)
	}
	w.Source = "/host"
	require.ErrorIs(t, verifyMounts([]nativeMount{r, tmp, w}, mounts, p), sandbox.ErrUnsupported)
	mounts[0].Destination = "/work,source=/host"
	_, err = mountArgs(mounts, p)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	mounts[0].Ref.ID = "../host"
	_, err = mountArgs(mounts, p)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.ErrorIs(t, verifyMounts(nil, mounts, p), sandbox.ErrInvalidInput)
}

func TestAppleCreateChecksReservedDiskBeforeNativeCreation(t *testing.T) {
	v := fixtureVolume("a")
	c, repo := testClient(t, expectCLI(t, cliStep{argv: "image list --format json",
		output: `[{"Configuration":{"Name":"node:24","Descriptor":{"Digest":"sha256:img"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"}}]}]`}, volumeStep()))
	require.NoError(t, repo.ReserveVolume(&v))
	require.NoError(t, repo.PublishVolume(v))
	req := appleCreateRequest("node:24")
	req.Mounts = []sandbox.ResolvedMount{{Ref: v.Ref(), Mount: sandbox.Mount{Volume: v.Name, Destination: "/data"}}}
	req.Security.ReadOnly = true
	_, err := c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	req.Security.ReadOnly = false
	_, err = c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	users, err := repo.VolumeUsers(v.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
}

func TestAppleMountVerificationRequiresTrustedHomeAndReadableState(t *testing.T) {
	t.Setenv("HOME", "relative")
	t.Setenv("USERPROFILE", "relative")
	require.Empty(t, volumePath(fixtureVolume("a").Ref()))
	c, _ := testClient(t, expectCLI(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.verifyConfiguration(ctx, fixturePublicID, containerInfo{}, sandbox.SecurityPolicy{}), context.Canceled)
}

func TestAppleLostMountBlocksStartAndExportUntilConfirmedRemoval(t *testing.T) {
	v := fixtureVolume("a")
	row := fixtureOwner()
	op := database.Operation{ID: "container:" + fixtureID, Kind: "create", PublicID: row.ID, PublicName: row.Name,
		RuntimeKind: "container", NativeID: fixtureID, NativeName: fixtureID, Token: fixtureID}
	stopped := inventoryStep(listJSON(fixtureID, "stopped", "[]"))
	c, repo := testClient(t, expectCLI(t, stopped, stopped, stopped,
		cliStep{argv: "delete --force " + fixtureID}, inventoryStep("invalid"),
		stopped,
		cliStep{argv: "delete --force " + fixtureID}, stopped, inventoryStep("[]")))
	require.NoError(t, repo.ReserveVolume(&v))
	require.NoError(t, repo.PublishVolume(v))
	m := sandbox.ResolvedMount{Ref: v.Ref(), Mount: sandbox.Mount{Volume: v.Name, Destination: "/data"}}
	require.NoError(t, repo.BeginCreate(op, m))
	require.NoError(t, repo.CommitCreation(op, row))
	require.NoError(t, c.AdoptCreation(t.Context(), row))
	_, err := c.Start(t.Context(), fixtureID)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = c.ExportRootFS(t.Context(), fixtureID, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	deleteOp, err := repo.BeginOperation("container", fixtureID, "delete", nil)
	require.NoError(t, err)
	require.Error(t, c.reconcile(t.Context(), *deleteOp))
	require.ErrorContains(t, c.reconcile(t.Context(), *deleteOp), "deletion unconfirmed")
	users, err := repo.VolumeUsers(v.ID, false)
	require.NoError(t, err)
	require.Equal(t, []string{row.ID}, users)
	require.NoError(t, c.reconcile(t.Context(), *deleteOp))
	users, err = repo.VolumeUsers(v.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
}
