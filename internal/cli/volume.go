package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/sandbox"
	"opensbx/internal/terminaltext"
	"opensbx/models"
)

func (o *options) parseMounts() ([]models.Mount, error) {
	if len(o.mounts) == 0 {
		return nil, nil
	}
	if o.snapshot != "" {
		return nil, errors.New("--mount cannot be used when restoring a snapshot")
	}
	mounts := make([]sandbox.Mount, 0, len(o.mounts))
	for _, raw := range o.mounts {
		src, target, ok := strings.Cut(raw, ":")
		volume, version, versioned := strings.Cut(src, "@")
		dest, mode, hasMode := strings.Cut(target, ":")
		if !ok || versioned && version == "" || hasMode && mode != "ro" || versioned != hasMode {
			return nil, errors.New("--mount requires VOLUME:/path or VOLUME@VERSION:/path:ro")
		}
		if o.workspace.enabled() && sandbox.PathsOverlap(dest, o.workspace.destination) {
			return nil, errors.New("--mount cannot overlap the workspace destination")
		}
		mounts = append(mounts, sandbox.Mount{Volume: volume, Version: version, Destination: dest, ReadOnly: hasMode})
	}
	policy := sandbox.SecurityPolicy{Profile: o.security.Profile, ReadOnly: o.security.ReadOnly != nil && *o.security.ReadOnly}
	if err := sandbox.ValidateMounts(mounts, policy); err != nil {
		return nil, fmt.Errorf("--mount: %w", err)
	}
	result := make([]models.Mount, len(mounts))
	for i, m := range mounts {
		result[i] = models.Mount(m)
	}
	return result, nil
}

func volume(ctx context.Context, c *client.Client, spec commandSpec, args []string, o *options, out io.Writer) error {
	var item models.Volume
	var items []models.Volume
	var err error
	switch spec.group + " " + spec.name {
	case "volume create":
		item, err = c.CreateVolume(ctx, models.CreateVolumeRequest{Name: args[0], SizeMiB: o.volumeSize})
	case "volume version create":
		item, err = c.CreateVolumeVersion(ctx, args[0], models.CreateVolumeVersionRequest{Name: o.name})
	case "volume ls":
		items, err = c.ListVolumes(ctx)
	case "volume version ls":
		items, err = c.ListVolumeVersions(ctx, args[0])
	case "volume inspect":
		item, err = c.InspectVolume(ctx, args[0])
	case "volume version inspect":
		item, err = c.InspectVolumeVersion(ctx, args[0], args[1])
	case "volume rm":
		err = c.DeleteVolume(ctx, args[0])
	case "volume version rm":
		err = c.DeleteVolumeVersion(ctx, args[0], args[1])
	default:
		return fmt.Errorf("unknown volume operation %q", spec.name)
	}
	if err != nil {
		return err
	}
	switch spec.name {
	case "ls":
		return volumeList(out, items, o)
	case "rm":
		return output(out, map[string]string{"id": args[len(args)-1], "status": "removed"}, o.json)
	default:
		return created(out, item.ID, item, o)
	}
}

func volumeList(out io.Writer, items []models.Volume, o *options) error {
	if o.json {
		return output(out, items, true)
	}
	if !o.quiet && terminaltext.IsTTY(out) {
		now := time.Now()
		rows := make([][]string, 0, len(items))
		for _, item := range items {
			quota, capacity := "none", "unknown"
			if item.SizeMiB > 0 {
				quota = fmt.Sprintf("%d MiB", item.SizeMiB)
			}
			if item.CapacityMiB > 0 {
				capacity = fmt.Sprintf("%d MiB", item.CapacityMiB)
			}
			rows = append(rows, []string{item.ID, item.Name, item.Runtime, quota, capacity, fmt.Sprint(len(item.Attachments)), relative(now, item.CreatedAt)})
		}
		return terminaltext.Table(out, []string{"ID", "NAME", "RUNTIME", "QUOTA", "CAPACITY", "ATTACHED", "CREATED"}, rows)
	}
	for _, item := range items {
		var err error
		if o.quiet {
			_, err = fmt.Fprintln(out, item.ID)
		} else {
			_, err = fmt.Fprintf(out, "%s\t%s\t%s\t%d\t%d\t%d\t%s\n", item.ID, terminaltext.Escape(item.Name, false), terminaltext.Escape(item.Runtime, false),
				item.SizeMiB, item.CapacityMiB, len(item.Attachments), item.CreatedAt.Format(time.RFC3339))
		}
		if err != nil {
			return err
		}
	}
	return nil
}
