package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/terminaltext"
	"opensbx/models"
)

func snapshot(ctx context.Context, c *client.Client, action string, args []string, o *options, out io.Writer) error {
	switch action {
	case "create":
		id, err := c.Resolve(ctx, args[0])
		if err != nil {
			return err
		}
		item, err := c.CreateSnapshot(ctx, id, models.CreateSnapshotRequest{Name: o.snapshotName})
		if err != nil {
			return err
		}
		return created(out, item.ID, item, o)
	case "ls":
		items, err := c.ListSnapshots(ctx)
		if err != nil {
			return err
		}
		return snapshotList(out, items, o)
	case "inspect":
		item, err := c.InspectSnapshot(ctx, args[0])
		if err != nil {
			return err
		}
		return output(out, item, o.json)
	case "rm":
		if err := c.DeleteSnapshot(ctx, args[0]); err != nil {
			return err
		}
		return output(out, map[string]string{"id": args[0], "status": "removed"}, o.json)
	default:
		return fmt.Errorf("unknown snapshot operation %q", action)
	}
}

func snapshotList(out io.Writer, items []models.Snapshot, o *options) error {
	if o.json {
		return output(out, items, true)
	}
	if !o.quiet && terminaltext.IsTTY(out) {
		now := time.Now()
		rows := make([][]string, 0, len(items))
		for _, item := range items {
			rows = append(rows, []string{item.ID, item.Name, item.SandboxID, item.Runtime, terminaltext.Bytes(uint64(max(0, item.Size))), relative(now, item.CreatedAt)})
		}
		return terminaltext.Table(out, []string{"ID", "NAME", "SANDBOX", "RUNTIME", "SIZE", "CREATED"}, rows)
	}
	for _, item := range items {
		var err error
		if o.quiet {
			_, err = fmt.Fprintln(out, terminaltext.Escape(item.ID, false))
		} else {
			_, err = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%d\t%s\n", terminaltext.Escape(item.ID, false), terminaltext.Escape(item.Name, false), terminaltext.Escape(item.SandboxID, false), terminaltext.Escape(item.Runtime, false), item.Size, item.CreatedAt.Format(time.RFC3339))
		}
		if err != nil {
			return err
		}
	}
	return nil
}
