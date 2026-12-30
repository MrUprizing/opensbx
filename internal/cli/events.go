package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/terminaltext"
	"opensbx/models"
)

func eventRow(e models.SandboxEvent) []string {
	name := e.Name
	if name == "" {
		name = e.SandboxID
	}
	detail := e.Reason
	switch {
	case e.ExitCode != nil:
		detail = fmt.Sprintf("exit %d", *e.ExitCode)
	case e.SnapshotID != "":
		detail = e.SnapshotID
	case e.ExpiresAt != nil && (e.Type == "sandbox.expiring" || e.Type == "sandbox.renewed"):
		detail = "expires " + e.ExpiresAt.Format(time.RFC3339)
	}
	duration := "-"
	if e.DurationMS != nil {
		duration = fmt.Sprintf("%dms", *e.DurationMS)
	}
	return []string{e.OccurredAt.Format(time.RFC3339), name, e.Type, detail, duration}
}

func showEvents(ctx context.Context, c *client.Client, args []string, o *options, out io.Writer) error {
	var id string
	path := client.Path("events")
	if len(args) > 0 {
		var err error
		id, err = c.Resolve(ctx, args[0])
		if err != nil {
			return err
		}
		path = client.Path("sandboxes", id, "events")
	}
	if o.follow {
		enc := json.NewEncoder(out)
		err := c.FollowEvents(ctx, func(e models.SandboxEvent) error {
			if id != "" && id != e.SandboxID {
				return nil
			}
			if o.json {
				return enc.Encode(e)
			}
			row := eventRow(e)
			for i := range row {
				row[i] = terminaltext.Escape(row[i], false)
			}
			_, err := fmt.Fprintf(out, "%s  %-18s  %-20s  %s  %s\n", row[0], row[1], row[2], row[3], row[4])
			return err
		})
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	var history models.SandboxEvents
	if err := c.Request(ctx, http.MethodGet, path, nil, &history); err != nil {
		return err
	}
	if o.json {
		return output(out, history, true)
	}
	rows := make([][]string, 0, len(history.Events))
	for _, e := range history.Events {
		rows = append(rows, eventRow(e))
	}
	if p := history.Pending; p != nil {
		rows = append(rows, []string{p.CreatedAt.Format(time.RFC3339), id, "pending: " + p.Kind, fmt.Sprintf("%d retries %s", p.RetryCount, p.LastErrorCode), "-"})
	}
	return terminaltext.Table(out, []string{"TIME", "SANDBOX", "EVENT", "DETAIL", "DURATION"}, rows)
}
