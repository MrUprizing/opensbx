package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/sandbox"
)

// Use the durable reservation on every boot, including the first one. Only
// mount descriptions reach PID 1. The launcher gets capacities and pinned
// descriptors in the same order, never volume identities or host paths.
func (c *Client) launch(ctx context.Context, publicID string, m *instance, disk *os.File, preparing bool) error {
	mounts, err := c.repo.WithContext(ctx).VolumeMounts(publicID)
	if err != nil {
		return err
	}
	var targets []sandbox.Mount
	for _, mount := range mounts {
		targets = append(targets, mount.Mount)
	}
	if err := sandbox.ValidateMounts(targets, m.Guest.Security); err != nil {
		return err
	}
	if !preparing && !slices.Equal(m.Guest.Mounts, targets) {
		return errors.New("unexpected change to Firecracker volume attachments")
	}
	m.Guest.Mounts = targets
	m.Request.Volumes = nil
	for _, mount := range mounts {
		f, err := c.attachVolume(ctx, m.Request.ID, mount)
		if err != nil {
			return err
		}
		defer f.Close()
		m.Request.Volumes = append(m.Request.Volumes, host.Volume{
			File: f, ReadOnly: mount.ReadOnly, CapacityMiB: mount.Ref.CapacityMiB,
		})
	}
	return c.backend.start(ctx, m, disk, preparing)
}

func (c *Client) readerDisk(id string, ref sandbox.VolumeRef) string {
	return filepath.Join(c.path(id), ref.ID+".ext4")
}

func (c *Client) attachVolume(ctx context.Context, id string, mount sandbox.ResolvedMount) (*os.File, error) {
	src, err := c.openVolume(mount.Ref)
	if err != nil {
		return nil, err
	}
	info, err := src.Stat()
	if err != nil || (mount.ReadOnly && info.Mode().Perm() != 0400) || (!mount.ReadOnly && info.Mode().Perm() != 0600) {
		src.Close()
		return nil, errors.New("unexpected Firecracker volume access mode")
	}
	if !mount.ReadOnly {
		return src, nil
	}
	defer src.Close()
	// Each reader gets an independent inode and jail ACL. Never grant a
	// VMM access to the immutable version or revoke another reader's ACL.
	copy, err := os.OpenFile(c.readerDisk(id, mount.Ref), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := rootfs.CopyVolume(ctx, copy, src, info.Size()); err != nil {
		copy.Close()
		return nil, err
	}
	if err := checkExt4(copy, mount.Ref.CapacityMiB); err != nil {
		copy.Close()
		return nil, err
	}
	return copy, nil
}

func (c *Client) revokeVolume(id string, mount sandbox.ResolvedMount) error {
	if mount.ReadOnly {
		return revokeDiskAccess(c.readerDisk(id, mount.Ref))
	}
	f, err := c.ownedVolume(mount.Ref)
	if err != nil {
		return err
	}
	defer f.Close()
	return revokeFileAccess(f)
}
