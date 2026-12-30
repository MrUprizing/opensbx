package docker

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/system"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

func securityCapabilities(info system.Info) sandbox.SecurityCapabilities {
	// Docker enforces the XFS project-quota prerequisite when creating the
	// layer. Do not send size to snapshotters that may silently ignore it.
	return sandbox.SecurityCapabilities{
		NetworkNone: true, ReadOnly: true, DropAllCapabilities: true,
		NoNewPrivileges: true, BoundedTmp: true, PIDs: info.PidsLimit,
		Storage: info.Driver == "overlay2" && slices.Contains(info.DriverStatus, [2]string{"Backing Filesystem", "xfs"}),
	}
}

func tmpOptions(size int64) string {
	return fmt.Sprintf("rw,nosuid,nodev,noexec,size=%dm,mode=1777", size)
}

func applySecurity(cfg *container.HostConfig, p sandbox.SecurityPolicy) {
	if p.Network == "none" {
		cfg.NetworkMode = "none"
	}
	cfg.ReadonlyRootfs = p.ReadOnly
	if p.DropAllCapabilities {
		cfg.CapDrop = []string{"ALL"}
	}
	if p.NoNewPrivileges {
		cfg.SecurityOpt = []string{"no-new-privileges=true"}
	}
	if p.PIDs > 0 {
		cfg.PidsLimit = &p.PIDs
	}
	if p.TmpMiB > 0 {
		cfg.Tmpfs = map[string]string{"/tmp": tmpOptions(p.TmpMiB)}
	}
	if p.StorageMiB > 0 {
		cfg.StorageOpt = map[string]string{"size": strconv.FormatInt(p.StorageMiB<<20, 10)}
	}
}

func verifySecurity(info container.InspectResponse, p sandbox.SecurityPolicy, mounts ...mount.Mount) error {
	h := info.HostConfig
	if len(mounts) > 0 {
		if err := checkVolumeMounts(info, mounts); err != nil {
			return err
		}
	} else {
		// Compatible images may declare their own anonymous volumes, but
		// explicit mounts always require a durable managed attachment.
		if h != nil && (len(h.Mounts) > 0 || len(h.Binds) > 0 || len(h.VolumesFrom) > 0) {
			return fmt.Errorf("%w: unexpected Docker mounts", sandbox.ErrUnsupported)
		}
		if len(info.Mounts) > 0 && (info.Config == nil || len(info.Config.Volumes) == 0) {
			return fmt.Errorf("%w: unexpected Docker storage", sandbox.ErrUnsupported)
		}
	}
	if !p.Constrained() {
		return nil
	}
	switch {
	case h == nil || h.Privileged:
	case p.Network == "none" && (!h.NetworkMode.IsNone() || len(h.PortBindings) != 0 || h.PublishAllPorts ||
		info.NetworkSettings != nil && len(extractPorts(info.NetworkSettings.Ports)) != 0):
	case p.ReadOnly && !h.ReadonlyRootfs:
	case p.DropAllCapabilities && (len(h.CapAdd) != 0 || !slices.ContainsFunc(h.CapDrop, func(v string) bool { return strings.EqualFold(v, "ALL") })):
	case p.NoNewPrivileges && !slices.Contains(h.SecurityOpt, "no-new-privileges=true") && !slices.Contains(h.SecurityOpt, "no-new-privileges"):
	case p.PIDs > 0 && (h.PidsLimit == nil || *h.PidsLimit != p.PIDs):
	case p.TmpMiB > 0 && h.Tmpfs["/tmp"] != tmpOptions(p.TmpMiB):
	case p.StorageMiB > 0 && h.StorageOpt["size"] != strconv.FormatInt(p.StorageMiB<<20, 10):
	case (p.ReadOnly || p.StorageMiB > 0) && (info.Config == nil || len(info.Config.Volumes) != 0):
	default:
		return nil
	}
	return fmt.Errorf("%w: Docker did not confirm the requested isolation policy", sandbox.ErrUnsupported)
}

func verifyIsolation(info container.InspectResponse, isolation string) error {
	if isolation == "gvisor" && (info.HostConfig == nil || info.HostConfig.Runtime != "runsc") {
		return fmt.Errorf("%w: Docker did not confirm the required runsc runtime", sandbox.ErrUnsupported)
	}
	return nil
}

func (c *Client) checkIsolation(row *database.Sandbox) error {
	if row.Isolation != c.isolation() {
		return fmt.Errorf("%w: existing sandbox %s has incompatible isolation %q; use its original isolation or a separate data directory", sandbox.ErrUnsupported, row.ID, row.Isolation)
	}
	return nil
}

func (c *Client) verifyStoredSecurity(ctx context.Context, id string, info container.InspectResponse) error {
	row, err := c.repo.WithContext(ctx).FindByNativeID(id)
	if err != nil {
		return err
	}
	if row == nil {
		return sandbox.ErrNotFound
	}
	return c.verifyOwnerSecurity(ctx, row, info)
}

func (c *Client) verifyOwnerIsolation(row *database.Sandbox, info container.InspectResponse) error {
	if row.RuntimeKind != "docker" || !matchesOwner(info, row.NativeID, row.AttemptToken) || row.Security == nil {
		return sandbox.ErrNotFound
	}
	if err := c.checkIsolation(row); err != nil {
		return err
	}
	return verifyIsolation(info, row.Isolation)
}

func (c *Client) verifyOwnerSecurity(ctx context.Context, row *database.Sandbox, info container.InspectResponse) error {
	if err := c.verifyOwnerIsolation(row, info); err != nil {
		return err
	}
	resolved, err := c.repo.WithContext(ctx).VolumeMounts(row.ID)
	if err != nil {
		return err
	}
	mounts, err := c.prepareMounts(ctx, resolved, *row.Security)
	if err != nil {
		return err
	}
	return verifySecurity(info, *row.Security, mounts...)
}

func matchesOwner(info container.InspectResponse, id, token string) bool {
	return id != "" && info.ID == id && token != "" && info.Config != nil && info.Config.Labels[ownerLabel] == token
}
