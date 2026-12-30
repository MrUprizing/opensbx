package applecontainer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"opensbx/internal/sandbox"
)

type nativeMount struct {
	Source, Destination string
	Options             []string
	Type                map[string]json.RawMessage
}

func validateMounts(mounts []sandbox.ResolvedMount, policy sandbox.SecurityPolicy) error {
	plain := make([]sandbox.Mount, len(mounts))
	for i, m := range mounts {
		if err := validateVolume(m.Ref); err != nil {
			return err
		}
		plain[i] = m.Mount
	}
	return sandbox.ValidateMounts(plain, policy)
}

func mountArgs(mounts []sandbox.ResolvedMount, policy sandbox.SecurityPolicy) ([]string, error) {
	if err := validateMounts(mounts, policy); err != nil {
		return nil, err
	}
	var args []string
	for _, m := range mounts {
		spec := "type=volume,source=" + volumeName(m.Ref) + ",target=" + m.Destination
		if m.ReadOnly {
			spec += ",readonly"
		}
		args = append(args, "--mount", spec)
	}
	return args, nil
}

func verifyMounts(actual []nativeMount, mounts []sandbox.ResolvedMount, policy sandbox.SecurityPolicy) error {
	if err := validateMounts(mounts, policy); err != nil {
		return err
	}
	mismatch := fmt.Errorf("%w: Apple Container did not confirm the requested mounts", sandbox.ErrUnsupported)
	// The CLI can reorder tmpfs and named volumes. Require a bijection by
	// destination, including when there were no attachments at all.
	byPath := make(map[string]nativeMount, len(actual))
	for _, m := range actual {
		if _, duplicate := byPath[m.Destination]; duplicate || len(m.Type) != 1 {
			return mismatch
		}
		byPath[m.Destination] = m
	}
	if policy.TmpMiB > 0 {
		tmp := byPath["/tmp"]
		var options map[string]json.RawMessage
		if tmp.Source != "tmpfs" || json.Unmarshal(tmp.Type["tmpfs"], &options) != nil || options == nil || len(options) != 0 ||
			!slices.Equal(tmp.Options, tmpOptions(policy.TmpMiB)) {
			return fmt.Errorf("%w: Apple Container did not confirm bounded /tmp", sandbox.ErrUnsupported)
		}
		delete(byPath, "/tmp")
	}
	if len(byPath) != len(mounts) {
		return mismatch
	}
	for _, want := range mounts {
		m := byPath[want.Destination]
		var volume struct{ Name, Format string }
		if json.Unmarshal(m.Type["volume"], &volume) != nil || volume.Name != volumeName(want.Ref) ||
			volume.Format != "ext4" || m.Source == "" || m.Source != volumePath(want.Ref) ||
			m.Options == nil || want.ReadOnly && !slices.Equal(m.Options, []string{"ro"}) || !want.ReadOnly && len(m.Options) != 0 {
			return mismatch
		}
	}
	return nil
}

func (c *Client) verifyVolumes(ctx context.Context, mounts []sandbox.ResolvedMount) error {
	if len(mounts) == 0 {
		return nil
	}
	inventory, err := c.volumeInventory(ctx)
	if err != nil {
		return err
	}
	for _, m := range mounts {
		if _, err := inventory.verified(m.Ref); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) verifyConfiguration(ctx context.Context, publicID string, info containerInfo, policy sandbox.SecurityPolicy) error {
	mounts, err := c.repo.WithContext(ctx).VolumeMounts(publicID)
	if err != nil {
		return err
	}
	if err := verifySecurity(info, policy, mounts...); err != nil {
		return err
	}
	return c.verifyVolumes(ctx, mounts)
}
