package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	moby "github.com/moby/moby/client"
)

const copyLabel = "io.opensbx.volume-copy"

// Names are derived from the durable destination intent so cleanup needs
// neither a successful create response nor a scan of Docker inventory.
func copyTag(dst sandbox.VolumeRef) string { return "localhost/opensbx-volume-copy:" + dst.ID }

func copyName(dst sandbox.VolumeRef, source bool) string {
	if source {
		return volumeName(dst) + "-reader"
	}
	return volumeName(dst) + "-writer"
}

func (c *Client) copyVolume(ctx context.Context, dst, src sandbox.VolumeRef) (err error) {
	tag := copyTag(dst)
	if exists, err := c.ImageExists(ctx, tag); err != nil {
		return err
	} else if exists {
		return sandbox.ErrConflict
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = errors.Join(err, c.removeCopyResources(cleanup, dst))
	}()
	// Import an empty tar locally. No guest filesystem, declared volumes,
	// image entrypoint, network fetch or executable is involved.
	stream, err := c.cli.ImageImport(ctx, moby.ImageImportSource{
		SourceName: "-", Source: bytes.NewReader(make([]byte, 1024)),
	}, tag, moby.ImageImportOptions{Changes: []string{"LABEL " + copyLabel + "=" + dst.Token}})
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := checkImageResponse(stream); err != nil {
		return err
	}
	image, err := c.copyImage(ctx, dst)
	if err != nil {
		return err
	}
	// Docker holds a container lock while streaming an archive. Use separate
	// never-started containers to avoid deadlocking on a large transfer.
	reader, err := c.copyContainer(ctx, image, dst, src, true)
	if err != nil {
		return err
	}
	writer, err := c.copyContainer(ctx, image, dst, dst, false)
	if err != nil {
		return err
	}
	// Include the mount root itself to preserve its ownership and permissions.
	// Docker extracts into the empty writer root; never unpack guest data here.
	archive, err := c.cli.CopyFromContainer(ctx, reader, moby.CopyFromContainerOptions{SourcePath: "/data"})
	if err != nil {
		return err
	}
	defer archive.Content.Close()
	_, err = c.cli.CopyToContainer(ctx, writer, moby.CopyToContainerOptions{DestinationPath: "/", Content: archive.Content})
	return err
}

func (c *Client) copyImage(ctx context.Context, dst sandbox.VolumeRef) (string, error) {
	image, err := c.cli.ImageInspect(ctx, copyTag(dst))
	if err != nil {
		return "", err
	}
	if image.ID == "" || image.Config == nil || image.Config.Labels[copyLabel] != dst.Token || len(image.Config.Volumes) != 0 {
		return "", errors.New("unexpected Docker volume copy image ownership or configuration")
	}
	return image.ID, nil
}

func (c *Client) copyContainer(ctx context.Context, image string, dst, data sandbox.VolumeRef, source bool) (string, error) {
	if err := c.VerifyVolumeData(ctx, data); err != nil {
		return "", err
	}
	name := copyName(dst, source)
	mounts := []mount.Mount{volumeMount(data, "/data", source)}
	result, err := c.cli.ContainerCreate(ctx, moby.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image: image, Cmd: []string{"/never-start"}, Labels: map[string]string{copyLabel: dst.Token},
		},
		HostConfig: &container.HostConfig{NetworkMode: "none", Mounts: mounts},
	})
	if err != nil {
		return "", err
	}
	if result.ID == "" || len(result.Warnings) > 0 {
		return "", errors.New("unconfirmed Docker volume copy container")
	}
	info, err := c.inspectCopyContainer(ctx, name, dst)
	if err != nil {
		return "", err
	}
	if info.ID != result.ID || info.Image != image || info.State == nil || info.State.Status != "created" {
		return "", errors.New("unexpected Docker volume copy container identity or state")
	}
	if err := checkVolumeMounts(info, mounts); err != nil {
		return "", err
	}
	return info.ID, c.VerifyVolumeData(ctx, data)
}

func (c *Client) inspectCopyContainer(ctx context.Context, name string, dst sandbox.VolumeRef) (container.InspectResponse, error) {
	result, err := c.cli.ContainerInspect(ctx, name, moby.ContainerInspectOptions{})
	info := result.Container
	if err == nil && (info.ID == "" || info.Name != "/"+name || info.Config == nil || info.Config.Labels[copyLabel] != dst.Token) {
		err = fmt.Errorf("unexpected Docker volume copy container ownership for %s", name)
	}
	return info, err
}

func (c *Client) removeCopyResources(ctx context.Context, dst sandbox.VolumeRef) error {
	for _, source := range []bool{true, false} {
		info, err := c.inspectCopyContainer(ctx, copyName(dst, source), dst)
		if err == nil {
			_, err = c.cli.ContainerRemove(ctx, info.ID, moby.ContainerRemoveOptions{})
		}
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	}
	_, err := c.copyImage(ctx, dst)
	if err == nil {
		_, err = c.cli.ImageRemove(ctx, copyTag(dst), moby.ImageRemoveOptions{})
	}
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}
