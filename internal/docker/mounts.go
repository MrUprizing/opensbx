package docker

import (
	"context"
	"fmt"
	"slices"

	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func volumeMount(ref sandbox.VolumeRef, target string, readOnly bool) mount.Mount {
	return mount.Mount{
		Type: mount.TypeVolume, Source: volumeName(ref), Target: target, ReadOnly: readOnly,
		VolumeOptions: &mount.VolumeOptions{NoCopy: true},
	}
}

func (c *Client) prepareMounts(ctx context.Context, resolved []sandbox.ResolvedMount, policy sandbox.SecurityPolicy) ([]mount.Mount, error) {
	if len(resolved) == 0 {
		return nil, nil
	}
	requests := make([]sandbox.Mount, len(resolved))
	for i, m := range resolved {
		requests[i] = m.Mount
		if policy.StorageMiB > 0 && !m.ReadOnly {
			return nil, fmt.Errorf("%w: Docker cannot limit writable volume storage", sandbox.ErrUnsupported)
		}
	}
	if err := sandbox.ValidateMounts(requests, policy); err != nil {
		return nil, err
	}
	if err := c.requireVolumes(ctx); err != nil {
		return nil, err
	}
	mounts := make([]mount.Mount, len(resolved))
	for i, m := range resolved {
		// Docker would silently create an empty volume for a missing name.
		if err := c.VerifyVolumeData(ctx, m.Ref); err != nil {
			return nil, fmt.Errorf("%w: cannot verify Docker mount: %w", sandbox.ErrUnsupported, err)
		}
		mounts[i] = volumeMount(m.Ref, m.Destination, m.ReadOnly)
	}
	return mounts, nil
}

// Docker reports both the requested configuration and the effective mounts.
// Check both, independent of order, before trusting a guest or exporting its root.
func checkVolumeMounts(info container.InspectResponse, expected []mount.Mount) error {
	h := info.HostConfig
	if h == nil || (h.Runtime != "runc" && h.Runtime != "io.containerd.runc.v2") || h.Privileged ||
		info.Config == nil || len(info.Config.Volumes) != 0 || len(h.Binds) != 0 || len(h.VolumesFrom) != 0 ||
		len(h.Mounts) != len(expected) || len(info.Mounts) != len(expected) {
		return fmt.Errorf("%w: unexpected Docker storage configuration", sandbox.ErrUnsupported)
	}
	for _, want := range expected {
		configured := slices.ContainsFunc(h.Mounts, func(m mount.Mount) bool {
			return m.Type == mount.TypeVolume && m.Source == want.Source && m.Target == want.Target && m.ReadOnly == want.ReadOnly &&
				m.VolumeOptions != nil && m.VolumeOptions.NoCopy && m.VolumeOptions.Subpath == "" && m.VolumeOptions.DriverConfig == nil
		})
		effective := slices.ContainsFunc(info.Mounts, func(m container.MountPoint) bool {
			return m.Type == mount.TypeVolume && m.Driver == "local" && m.Name == want.Source &&
				m.Destination == want.Target && m.RW == !want.ReadOnly
		})
		if !configured || !effective {
			return fmt.Errorf("%w: Docker did not confirm managed volume mount", sandbox.ErrUnsupported)
		}
	}
	return nil
}
