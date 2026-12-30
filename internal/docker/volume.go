package docker

import (
	"context"
	"errors"
	"fmt"

	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/volume"
	moby "github.com/moby/moby/client"
)

var _ sandbox.VolumeDriver = (*Client)(nil)

const volumeLabel = "io.opensbx.volume"

func volumeName(ref sandbox.VolumeRef) string { return "opensbx-" + ref.ID }

func validateVolume(ref sandbox.VolumeRef) error {
	if !ref.Valid() {
		return sandbox.ErrInvalidInput
	}
	if ref.SizeMiB != 0 || ref.CapacityMiB != 0 {
		return fmt.Errorf("%w: Docker volumes do not support quotas", sandbox.ErrUnsupported)
	}
	return nil
}

func (c *Client) requireVolumes(ctx context.Context) error {
	caps, err := c.Capabilities(ctx)
	if err != nil {
		return err
	}
	if !caps.Volumes.Enabled {
		return fmt.Errorf("%w: Docker volumes require runc", sandbox.ErrUnsupported)
	}
	return nil
}

func checkVolume(v volume.Volume, ref sandbox.VolumeRef) error {
	// A local driver with options can itself be a bind or a remote mount.
	if v.Name != volumeName(ref) || v.Labels[volumeLabel] != ref.Token || v.Driver != "local" || len(v.Options) != 0 {
		return fmt.Errorf("%w: Docker volume ownership or driver mismatch for %s", sandbox.ErrUnsupported, ref.ID)
	}
	return nil
}

func (c *Client) VerifyVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	if err := validateVolume(ref); err != nil {
		return err
	}
	result, err := c.cli.VolumeInspect(ctx, volumeName(ref), moby.VolumeInspectOptions{})
	if errdefs.IsNotFound(err) {
		return sandbox.ErrVolumeNotFound
	}
	if err != nil {
		return err
	}
	return checkVolume(result.Volume, ref)
}

func (c *Client) CreateVolumeData(ctx context.Context, dst sandbox.VolumeRef, src *sandbox.VolumeRef) (int64, error) {
	if err := validateVolume(dst); err != nil {
		return 0, err
	}
	if err := c.requireVolumes(ctx); err != nil {
		return 0, err
	}
	if src != nil {
		if src.ID == dst.ID {
			return 0, sandbox.ErrInvalidInput
		}
		if err := c.VerifyVolumeData(ctx, *src); err != nil {
			return 0, err
		}
	}
	// Docker's create is idempotent by name. Never populate a preexisting
	// destination, even if it belongs to an earlier interrupted copy.
	if err := c.VerifyVolumeData(ctx, dst); !errors.Is(err, sandbox.ErrVolumeNotFound) {
		if err == nil {
			err = sandbox.ErrConflict
		}
		return 0, err
	}
	result, err := c.cli.VolumeCreate(ctx, moby.VolumeCreateOptions{
		Name: volumeName(dst), Driver: "local", Labels: map[string]string{volumeLabel: dst.Token},
	})
	if err != nil {
		return 0, err
	}
	if err := checkVolume(result.Volume, dst); err != nil {
		return 0, err
	}
	if src != nil {
		return 0, c.copyVolume(ctx, dst, *src)
	}
	return 0, nil
}

func (c *Client) RemoveVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	if err := validateVolume(ref); err != nil {
		return err
	}
	// A crash may have left copy resources even if the data is gone.
	if err := c.removeCopyResources(ctx, ref); err != nil {
		return err
	}
	err := c.VerifyVolumeData(ctx, ref)
	if errors.Is(err, sandbox.ErrVolumeNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = c.cli.VolumeRemove(ctx, volumeName(ref), moby.VolumeRemoveOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}
