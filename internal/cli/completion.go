package cli

import (
	"context"
	"io"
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
		if afterSeparator || len(args) != 0 || spec.min == 0 || spec.acceptsImage() {
			return nil, directive
		}
		return targetCompletions(cmd, prefix, spec.group == "snapshot" && spec.name != "create")
	}
}

func snapshotCompletions(cmd *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
	return targetCompletions(cmd, prefix, true)
}

func targetCompletions(cmd *cobra.Command, prefix string, snapshots bool) ([]string, cobra.ShellCompDirective) {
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
		if strings.HasPrefix(value, prefix) && safeSuggestion(value) && (!snapshots || resourceid.Valid(value)) {
			choices = append(choices, value)
		}
	}
	if snapshots {
		items, err := c.ListSnapshots(ctx)
		if err != nil {
			return nil, directive
		}
		for _, item := range items {
			add(item.ID)
			if item.Name != item.ID {
				add(item.Name)
			}
		}
	} else {
		var response struct {
			Sandboxes []models.SandboxSummary `json:"sandboxes"`
		}
		if c.Request(ctx, "GET", client.Path("sandboxes"), nil, &response) != nil {
			return nil, directive
		}
		for _, item := range response.Sandboxes {
			add(item.ID)
			if item.Name != item.ID {
				add(item.Name)
			}
		}
	}
	return choices, directive
}

func safeSuggestion(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.'
	}) == -1
}

// Complete is a compatibility entrypoint to Cobra's native completion protocol,
// including its final directive record. It does not generate or eval shell code.
func Complete(args []string, out io.Writer) error {
	if len(args) == 0 {
		args = []string{""}
	}
	return Run(context.Background(), append([]string{cobra.ShellCompNoDescRequestCmd}, args...), strings.NewReader(""), out, io.Discard)
}
