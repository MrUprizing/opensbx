package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"opensbx/internal/terminaltext"
	"opensbx/models"
)

func relative(now, when time.Time) string {
	d := when.Sub(now)
	if d.Abs() < time.Second {
		return "now"
	}
	unit, suffix := time.Second, "s"
	if d.Abs() >= time.Hour {
		unit, suffix = time.Hour, "h"
	} else if d.Abs() >= time.Minute {
		unit, suffix = time.Minute, "m"
	}
	label := fmt.Sprintf("%d%s", d.Abs()/unit, suffix)
	if d < 0 {
		return label + " ago"
	}
	return "in " + label
}

func sandboxTable(out io.Writer, items []models.SandboxSummary) error {
	now := time.Now()
	rows := make([][]string, 0, len(items))
	for _, sb := range items {
		image := sb.ImageRef
		if image == "" {
			image = sb.Image
		}
		expiration := "-"
		if sb.ExpiresAt != nil {
			expiration = relative(now, *sb.ExpiresAt)
		}
		rows = append(rows, []string{sb.ID, sb.Name, image, sb.Status, expiration, strings.Join(sb.Ports, ", "), sb.URL})
	}
	return terminaltext.Table(out, []string{"ID", "NAME", "IMAGE", "STATUS", "EXPIRES", "PORTS", "URL"}, rows)
}

func commandTable(out io.Writer, items []models.CommandDetail) error {
	now := time.Now()
	rows := make([][]string, 0, len(items))
	for _, cmd := range items {
		status := "running"
		if cmd.ExitCode != nil {
			status = fmt.Sprintf("exit %d", *cmd.ExitCode)
		} else if cmd.Unobserved || cmd.FinishedAt != nil {
			status = "unknown"
		}
		rows = append(rows, []string{cmd.ID, cmd.Name, status, relative(now, time.UnixMilli(cmd.StartedAt)), cmd.Cwd})
	}
	return terminaltext.Table(out, []string{"ID", "PROGRAM", "STATUS", "STARTED", "CWD"}, rows)
}
