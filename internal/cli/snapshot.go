package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/terminaltext"
	"opensbx/models"
)

const restoreWarning = "Snapshot files may contain secrets."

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
	case "tree":
		tree, err := c.SnapshotTree(ctx)
		if err != nil {
			return err
		}
		if o.json {
			return output(out, tree, true)
		}
		return snapshotTree(out, tree)
	case "prune":
		report, err := c.PruneSnapshots(ctx, models.PruneRequest{DryRun: o.pruneDryRun, Confirm: o.yes})
		if err != nil {
			return err
		}
		if o.json {
			return output(out, report, true)
		}
		return pruneReport(out, report)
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

func snapshotTree(out io.Writer, tree models.SnapshotTree) error {
	const maxIndent = 32
	for _, node := range tree.Nodes {
		s := node.Snapshot
		var line strings.Builder
		line.WriteString(strings.Repeat("  ", min(max(node.Depth, 0), maxIndent)))
		line.WriteString(terminaltext.Escape(s.ID, false))
		if s.Name != "" {
			fmt.Fprintf(&line, " (%s)", terminaltext.Escape(s.Name, false))
		}
		fmt.Fprintf(&line, " sandbox=%s", terminaltext.Escape(s.SandboxID, false))
		if s.ClonedFrom != "" {
			fmt.Fprintf(&line, " cloned_from=%s", terminaltext.Escape(s.ClonedFrom, false))
		}
		if s.ParentSnapshotID != "" {
			fmt.Fprintf(&line, " parent=%s", terminaltext.Escape(s.ParentSnapshotID, false))
		}
		if node.MissingParent {
			line.WriteString(" (missing parent)")
		}
		if _, err := fmt.Fprintf(out, "%s trigger=%s size=%d bytes\n", line.String(), terminaltext.Escape(s.Trigger, false), s.Size); err != nil {
			return err
		}
	}
	return nil
}

func pruneReport(out io.Writer, report models.PruneReport) error {
	w := &checkedOutput{Writer: out}
	fmt.Fprintf(w, "dry_run: %t\nbudget_bytes: %d\nused_bytes: %d\nreclaimable_bytes: %d\nover_budget_bytes: %d\n",
		report.DryRun, report.BudgetBytes, report.UsedBytes, report.ReclaimableBytes, report.OverBudgetBytes)
	printItems := func(label string, items []models.PruneItem) {
		fmt.Fprintf(w, "%s: %d\n", label, len(items))
		for _, item := range items {
			fmt.Fprintf(w, "  %s sandbox=%s size=%d bytes reason=%s\n", terminaltext.Escape(item.ID, false),
				terminaltext.Escape(item.SandboxID, false), item.Size, terminaltext.Escape(item.Reason, false))
		}
	}
	printItems("candidates", report.Candidates)
	printItems("protected", report.Protected)
	fmt.Fprintf(w, "deferred: %d\n", len(report.Deferred))
	for _, id := range report.Deferred {
		fmt.Fprintf(w, "  %s\n", terminaltext.Escape(id, false))
	}
	return w.Err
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
