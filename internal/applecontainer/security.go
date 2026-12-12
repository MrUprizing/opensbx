package applecontainer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"opensbx/internal/sandbox"
)

func tmpOptions(size int64) []string {
	return []string{"nosuid", "nodev", "noexec", fmt.Sprintf("size=%dm", size), "mode=1777"}
}

func securityArgs(p sandbox.SecurityPolicy) ([]string, error) {
	if p.NoNewPrivileges || p.PIDs != 0 || p.StorageMiB != 0 {
		return nil, fmt.Errorf("%w: unsupported Apple Container isolation policy", sandbox.ErrUnsupported)
	}
	var args []string
	if p.Network == "none" {
		args = append(args, "--network", "none")
	}
	if p.ReadOnly {
		args = append(args, "--read-only")
	}
	if p.TmpMiB > 0 {
		args = append(args, "--tmpfs", "/tmp:"+strings.Join(tmpOptions(p.TmpMiB), ","))
	}
	if p.DropAllCapabilities {
		args = append(args, "--cap-drop", "ALL")
	}
	return args, nil
}

func verifySecurity(info containerInfo, p sandbox.SecurityPolicy) error {
	if _, err := securityArgs(p); err != nil {
		return err
	}
	cfg := info.Configuration
	if p.TmpMiB > 0 {
		if len(cfg.Mounts) != 1 || cfg.Mounts[0].Destination != "/tmp" || cfg.Mounts[0].Source != "tmpfs" ||
			!slices.Equal(cfg.Mounts[0].Options, tmpOptions(p.TmpMiB)) {
			return fmt.Errorf("%w: Apple Container did not confirm bounded /tmp", sandbox.ErrUnsupported)
		}
	}
	if p.Network == "none" && (cfg.Networks == nil || len(cfg.Networks) != 0 || len(cfg.PublishedPorts) != 0) ||
		p.ReadOnly && !cfg.ReadOnly ||
		p.DropAllCapabilities && (!slices.Contains(cfg.CapDrop, "ALL") || len(cfg.CapAdd) != 0) {
		return fmt.Errorf("%w: Apple Container did not confirm the requested isolation policy", sandbox.ErrUnsupported)
	}
	return nil
}

func (c *Client) verifyCreation(ctx context.Context, id string, p sandbox.SecurityPolicy) error {
	inventory, err := c.inventory(ctx)
	if err != nil {
		return err
	}
	info, err := ownedInventoryEntry(inventory, id)
	if err != nil {
		return err
	}
	return verifySecurity(info, p)
}
