package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/config"
	"opensbx/internal/terminaltext"
	"opensbx/models"

	"github.com/spf13/cobra"
)

func newWarmCommand(streams streams) *cobra.Command {
	var count int
	var all bool
	var dataDir string
	command := func(use, short string, args cobra.PositionalArgs, run func(*cobra.Command, *client.Client, []string) error) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: args, Annotations: map[string]string{"management": "true"},
			RunE: func(cmd *cobra.Command, args []string) error {
				if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
					return errors.New("--quiet is not supported for warm commands")
				}
				addr, _ := cmd.Flags().GetString("addr")
				c, err := client.NewLocal(addr, os.Getenv("API_KEY"), dataDir)
				if err != nil {
					return err
				}
				defer c.Close()
				return run(cmd, c, args)
			}}
	}
	out := streams.out
	var opts options
	warm := command("warm IMAGE", "Keep single-use sandboxes ready for a local image", cobra.ExactArgs(1), func(cmd *cobra.Command, c *client.Client, args []string) error {
		if args[0] == "" || count < 1 || count > 8 {
			return errors.New("warm requires an image and --count between 1 and 8")
		}
		if err := opts.isolationFlags(cmd); err != nil {
			return err
		}
		req := models.WarmRequest{Image: args[0], Count: count}
		if opts.security != (models.SecurityOptions{}) {
			req.Security = &opts.security
		}
		var status models.WarmStatus
		start := time.Now()
		if err := c.Request(cmd.Context(), "POST", client.Path("warm"), req, &status); err != nil {
			return err
		}
		if asJSON(cmd) {
			return output(out, status, true)
		}
		_, err := fmt.Fprintf(out, "%s: %d/%d ready in %s\n", terminaltext.Escape(status.Image, false), status.Ready, status.Target, time.Since(start).Round(time.Millisecond))
		return err
	})
	warm.GroupID = "resources"
	warm.Example = "  opensbx warm node:22-alpine --count 2\n  opensbx warm ls\n  opensbx warm history off"
	warm.PersistentFlags().StringVar(&dataDir, "data-dir", config.DefaultDataDir(), "Local server directory for automatic authentication")
	_ = warm.MarkPersistentFlagDirname("data-dir")
	warm.Flags().IntVar(&count, "count", 1, "Target idle sandboxes (1-8)")
	opts.bindSecurity(warm)
	list := command("ls", "List manual and automatic reserves", cobra.NoArgs, func(cmd *cobra.Command, c *client.Client, _ []string) error {
		var items []models.WarmStatus
		if err := c.Request(cmd.Context(), "GET", client.Path("warm"), nil, &items); err != nil {
			return err
		}
		if asJSON(cmd) {
			return output(out, items, true)
		}
		rows := make([][]string, 0, len(items))
		for _, item := range items {
			last := "-"
			if item.LastUsed != nil {
				last = relative(time.Now(), *item.LastUsed)
			}
			if item.Paused {
				item.Mode += " (memory pressure)"
			}
			rows = append(rows, []string{item.Image, strconv.Itoa(item.Ready), strconv.Itoa(item.Target), item.Mode, item.Network, last})
		}
		return terminaltext.Table(out, []string{"IMAGE", "READY", "TARGET", "MODE", "NETWORK", "LAST USED"}, rows)
	})
	rm := command("rm [IMAGE]", "Release idle sandboxes for one image or --all", cobra.MaximumNArgs(1), func(cmd *cobra.Command, c *client.Client, args []string) error {
		if (len(args) == 1) == all || len(args) == 1 && args[0] == "" {
			return errors.New("warm rm requires either IMAGE or --all")
		}
		req := models.RemoveWarmRequest{All: all}
		if !all {
			req.Image = args[0]
		}
		if err := c.Request(cmd.Context(), "DELETE", client.Path("warm"), req, nil); err != nil {
			return err
		}
		return output(out, map[string]string{"status": "removed"}, asJSON(cmd))
	})
	rm.Flags().BoolVar(&all, "all", false, "Remove all current reserves")
	history := &cobra.Command{Use: "history", Short: "Control which images --prewarm remembers between restarts", Args: cobra.NoArgs}
	for action, short := range map[string]string{"ls": "List remembered images", "on": "Remember recently used images", "off": "Stop reading and recording history for automatic warming", "clear": "Forget remembered images without changing live reserves"} {
		history.AddCommand(command(action, short, cobra.NoArgs, func(cmd *cobra.Command, c *client.Client, _ []string) error {
			return warmHistory(cmd, c, action, out)
		}))
	}
	metrics := command("metrics", "Show creation times and reserve hits and misses by image digest", cobra.NoArgs, func(cmd *cobra.Command, c *client.Client, _ []string) error {
		var items []models.ImageMetrics
		if err := c.Request(cmd.Context(), "GET", client.Path("warm", "metrics"), nil, &items); err != nil {
			return err
		}
		if asJSON(cmd) {
			return output(out, items, true)
		}
		rows := make([][]string, 0, len(items))
		for _, item := range items {
			rows = append(rows, []string{item.Runtime, item.Image, strconv.FormatInt(item.Creations, 10),
				fmt.Sprintf("%.1fms", item.AverageMS), strconv.FormatInt(item.WarmHits, 10),
				strconv.FormatInt(item.WarmMisses, 10), relative(time.Now(), item.LastUsed)})
		}
		return terminaltext.Table(out, []string{"RUNTIME", "IMAGE", "CREATIONS", "AVERAGE", "HITS", "MISSES", "LAST USED"}, rows)
	})
	warm.AddCommand(list, rm, history, metrics)
	return warm
}

func warmHistory(cmd *cobra.Command, c *client.Client, action string, out io.Writer) error {
	method, path := "GET", client.Path("warm", "history")
	if action != "ls" {
		method, path = "POST", client.Path("warm", "history", action)
	}
	var history models.WarmHistory
	if err := c.Request(cmd.Context(), method, path, nil, &history); err != nil {
		return err
	}
	if asJSON(cmd) {
		return output(out, history, true)
	}
	state := "off"
	if history.Enabled {
		state = "on"
	}
	if action == "clear" {
		_, err := fmt.Fprintln(out, "Prewarm history cleared.")
		return err
	}
	if _, err := fmt.Fprintln(out, "Prewarm history:", state); err != nil || len(history.Images) == 0 {
		return err
	}
	rows := make([][]string, 0, len(history.Images))
	for _, entry := range history.Images {
		rows = append(rows, []string{entry.Image, relative(time.Now(), entry.LastUsed)})
	}
	return terminaltext.Table(out, []string{"IMAGE", "LAST USED"}, rows)
}
