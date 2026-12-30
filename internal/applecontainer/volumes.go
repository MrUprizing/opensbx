package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"opensbx/internal/sandbox"
)

var _ sandbox.VolumeDriver = (*Client)(nil)

const volumeLabel = "io.opensbx.volume"

type volumeConfig struct {
	Name, Driver, Format, Source string
	Labels                       map[string]string
	SizeInBytes                  int64
}

func volumeName(ref sandbox.VolumeRef) string { return "opensbx-" + ref.ID }

func volumePath(ref sandbox.VolumeRef) string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "com.apple.container", "volumes", volumeName(ref), "volume.img")
}

func validateVolume(ref sandbox.VolumeRef) error {
	// The native formatter silently rounds smaller images up to 128 MiB
	// without updating sizeInBytes. The validated ext4 layout uses 32-bit
	// block counts and 4 KiB blocks.
	size := max(ref.SizeMiB, ref.CapacityMiB)
	if !ref.Valid() || size != 0 && (size < 128 || size >= 1<<24) {
		return fmt.Errorf("%w: invalid Apple volume identity or size (128 MiB to less than 16 TiB)", sandbox.ErrInvalidInput)
	}
	return nil
}

type volumeInventory map[string]volumeConfig

// An exact list distinguishes absence from an unsuccessful inspect without
// interpreting CLI diagnostics. No native resource is adopted from this list.
func (c *Client) volumeInventory(ctx context.Context) (volumeInventory, error) {
	data, err := c.run(ctx, nil, "volume", "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID            string
		Configuration volumeConfig
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &rows) != nil || rows == nil {
		return nil, errors.New("invalid Apple volume list JSON")
	}
	inventory := make(volumeInventory, len(rows))
	for _, row := range rows {
		if _, duplicate := inventory[row.ID]; duplicate || row.ID == "" || row.ID != row.Configuration.Name {
			return nil, errors.New("invalid Apple volume list identity")
		}
		inventory[row.ID] = row.Configuration
	}
	return inventory, nil
}

func (inventory volumeInventory) verified(ref sandbox.VolumeRef) (volumeConfig, error) {
	v, ok := inventory[volumeName(ref)]
	// Compensation also runs for a rejected quota, before a native create.
	if !ok && ref.Valid() {
		return volumeConfig{}, sandbox.ErrVolumeNotFound
	}
	if err := validateVolume(ref); err != nil {
		return volumeConfig{}, err
	}
	size := max(ref.SizeMiB, ref.CapacityMiB)
	if v.Labels[ownerLabel] != ref.Token || v.Labels[volumeLabel] != ref.ID ||
		v.Driver != "local" || v.Format != "ext4" || v.Source == "" || v.Source != volumePath(ref) ||
		v.SizeInBytes < 128<<20 || v.SizeInBytes >= 1<<44 || v.SizeInBytes%(1<<20) != 0 ||
		size != 0 && v.SizeInBytes != size<<20 {
		return volumeConfig{}, fmt.Errorf("%w: Apple volume identity or capacity mismatch", sandbox.ErrConflict)
	}
	if err := checkVolumeImage(v); err != nil {
		return volumeConfig{}, err
	}
	return v, nil
}

func (c *Client) CreateVolumeData(ctx context.Context, dst sandbox.VolumeRef, src *sandbox.VolumeRef) (int64, error) {
	if err := validateVolume(dst); err != nil {
		return 0, err
	}
	before, err := c.volumeInventory(ctx)
	if err != nil {
		return 0, err
	}
	name := volumeName(dst)
	if _, exists := before[name]; exists {
		return 0, fmt.Errorf("%w: Apple volume already exists", sandbox.ErrConflict)
	}
	size := max(dst.SizeMiB, dst.CapacityMiB)
	if src != nil {
		source, err := before.verified(*src)
		if err != nil {
			return 0, err
		}
		if size != 0 && size != source.SizeInBytes>>20 {
			return 0, fmt.Errorf("%w: version capacity must match source", sandbox.ErrInvalidInput)
		}
		size = source.SizeInBytes >> 20
		dst.CapacityMiB = size
	}
	args := []string{"volume", "create", "--label", ownerLabel + "=" + dst.Token, "--label", volumeLabel + "=" + dst.ID}
	if size != 0 {
		args = append(args, "-s", fmt.Sprintf("%dM", size))
	}
	if _, err := c.run(ctx, nil, append(args, name)...); err != nil {
		return 0, err
	}
	// The service retains the unpublished row for cleanup on any failure.
	after, err := c.volumeInventory(ctx)
	if err != nil {
		return 0, err
	}
	target, err := after.verified(dst)
	if err != nil {
		return 0, err
	}
	if src != nil {
		source, err := after.verified(*src)
		if err != nil {
			return 0, err
		}
		if err := cloneVolumeImage(source, target); err != nil {
			return 0, err
		}
		if err := c.VerifyVolumeData(ctx, dst); err != nil {
			return 0, err
		}
	}
	return target.SizeInBytes >> 20, nil
}

func (c *Client) VerifyVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	inventory, err := c.volumeInventory(ctx)
	if err != nil {
		return err
	}
	_, err = inventory.verified(ref)
	return err
}

func (c *Client) RemoveVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	inventory, err := c.volumeInventory(ctx)
	if err != nil {
		return err
	}
	_, err = inventory.verified(ref)
	if errors.Is(err, sandbox.ErrVolumeNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := c.run(ctx, nil, "volume", "delete", volumeName(ref)); err != nil {
		return err
	}
	remaining, err := c.volumeInventory(ctx)
	if err != nil {
		return err
	}
	if _, exists := remaining[volumeName(ref)]; exists {
		return fmt.Errorf("%w: Apple volume deletion unconfirmed", sandbox.ErrConflict)
	}
	return nil
}
