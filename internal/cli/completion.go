package cli

import (
	"context"
	"os"
	"strings"
	"time"
	"unicode"

	"opensbx/internal/client"
	"opensbx/internal/client/resourceid"
	"opensbx/models"

	"github.com/spf13/cobra"
)

func newCompletionCommand(root *cobra.Command) *cobra.Command {
	cmd := &cobra.Command{Use: "completion", Short: "Generate shell completion (never installs it)", GroupID: "other", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	for _, shell := range []string{"bash", "zsh", "fish"} {
		cmd.AddCommand(&cobra.Command{Use: shell, Short: "Print native Cobra " + shell + " completion", Args: cobra.NoArgs,
			Example: "  opensbx completion " + shell,
			RunE: func(cmd *cobra.Command, _ []string) error {
				switch shell {
				case "bash":
					return root.GenBashCompletionV2(cmd.OutOrStdout(), true)
				case "zsh":
					return root.GenZshCompletion(cmd.OutOrStdout())
				default:
					return root.GenFishCompletion(cmd.OutOrStdout(), true)
				}
			},
		})
	}
	return cmd
}

// Pinned Cobra performs a synthetic -- parse before a real completion parse;
// pinned pflag retains stale ArgsLenAtDash in that second parse. Capture only the
// actual completed separator boundary here, never dispatch or parse user flags.
func completionAfterSeparator(args []string) bool {
	if len(args) < 2 {
		return false
	}
	request := false
	for _, arg := range args[:len(args)-1] {
		if arg == cobra.ShellCompRequestCmd || arg == cobra.ShellCompNoDescRequestCmd {
			request = true
		}
		if request && arg == "--" {
			return true
		}
	}
	return false
}

func fixedCompletions(values ...string) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
		var result []string
		for _, value := range values {
			if strings.HasPrefix(value, prefix) {
				result = append(result, value)
			}
		}
		return result, cobra.ShellCompDirectiveNoFileComp
	}
}

func resourceCompletions(spec commandSpec, afterSeparator bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		directive := cobra.ShellCompDirectiveNoFileComp
		if !afterSeparator && (spec.name == "push" && len(args) == 1 || spec.name == "pull" && len(args) == 2) {
			return nil, cobra.ShellCompDirectiveDefault
		}
		if afterSeparator || len(args) >= spec.min || spec.acceptsImage() || spec.name == "ensure" {
			return nil, directive
		}
		if spec.isVolume() {
			if spec.group == "volume" && spec.name == "create" {
				return nil, directive
			}
			if len(args) == 1 {
				return targetCompletions(cmd, prefix, "volume version", args[0])
			}
			return targetCompletions(cmd, prefix, "volume", "")
		}
		if len(args) != 0 {
			return nil, directive
		}
		if spec.group == "snapshot" && spec.name != "create" {
			return snapshotCompletions(cmd, args, prefix)
		}
		return targetCompletions(cmd, prefix, "sandbox", "")
	}
}

func snapshotCompletions(cmd *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
	return targetCompletions(cmd, prefix, "snapshot", "")
}

func mountCompletions(cmd *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
	const directive = cobra.ShellCompDirectiveNoFileComp | cobra.ShellCompDirectiveNoSpace
	if strings.Contains(prefix, ":") {
		return nil, directive
	}
	if parent, version, ok := strings.Cut(prefix, "@"); ok {
		choices, _ := targetCompletions(cmd, version, "volume version", parent)
		for i := range choices {
			choices[i] = parent + "@" + choices[i]
		}
		return choices, directive
	}
	choices, _ := targetCompletions(cmd, prefix, "volume", "")
	return choices, directive
}

func targetCompletions(cmd *cobra.Command, prefix, collection, parent string) ([]string, cobra.ShellCompDirective) {
	const directive = cobra.ShellCompDirectiveNoFileComp
	addr, _ := cmd.Flags().GetString("addr")
	dir, _ := cmd.Flags().GetString("data-dir")
	c, err := client.NewLocal(addr, os.Getenv("API_KEY"), dir)
	if err != nil {
		return nil, directive
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(cmd.Context(), 300*time.Millisecond)
	defer cancel()
	var choices []string
	add := func(value string) {
		if strings.HasPrefix(value, prefix) && safeSuggestion(value) && (collection == "sandbox" || resourceid.Valid(value)) {
			choices = append(choices, value)
		}
	}
	addResource := func(id, name string) {
		add(id)
		if name != id {
			add(name)
		}
	}
	switch collection {
	case "volume", "volume version":
		var items []models.Volume
		if collection == "volume" {
			items, err = c.ListVolumes(ctx)
		} else {
			items, err = c.ListVolumeVersions(ctx, parent)
		}
		if err != nil {
			return nil, directive
		}
		for _, item := range items {
			addResource(item.ID, item.Name)
		}
	case "snapshot":
		items, err := c.ListSnapshots(ctx)
		if err != nil {
			return nil, directive
		}
		for _, item := range items {
			addResource(item.ID, item.Name)
		}
	case "sandbox":
		response, err := c.ListSandboxes(ctx, nil, false)
		if err != nil {
			return nil, directive
		}
		for _, item := range response.Sandboxes {
			addResource(item.ID, item.Name)
		}
	}
	return choices, directive
}

func safeSuggestion(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.'
	}) == -1
}
