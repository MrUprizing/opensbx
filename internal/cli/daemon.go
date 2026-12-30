package cli

import (
	"errors"
	"fmt"
	"io"

	"opensbx/internal/config"

	"github.com/spf13/cobra"
)

const runtimeChoices = "docker, container (Apple) or firecracker (Linux amd64/arm64)"

var completeRuntime = fixedCompletions("docker", "container", "firecracker")

func bindServerOptions(cmd *cobra.Command, cfg *config.Config, hook func(*config.Config, io.Writer) error) {
	fs := cmd.Flags()
	var budget string
	fs.StringVar(&cfg.Runtime, "runtime", cfg.Runtime, "Runtime: "+runtimeChoices)
	if cmd.Name() != "stop" {
		fs.StringVar(&budget, "snapshot-budget", "10GiB", "Storage budget for automatic snapshots on this runtime")
		fs.BoolVar(&cfg.Prewarm, "prewarm", cfg.Prewarm, "Start single-use sandboxes for recent local images, including saved history")
		fs.StringVar(&cfg.Isolation, "isolation", cfg.Isolation, "Sandbox isolation: default or gvisor (Docker runsc only)")
		_ = cmd.RegisterFlagCompletionFunc("isolation", fixedCompletions("default", "gvisor"))
		fs.StringVar(&cfg.MinimumProfile, "minimum-profile", cfg.MinimumProfile, "Minimum sandbox isolation: compatible or restricted")
		_ = cmd.RegisterFlagCompletionFunc("minimum-profile", fixedCompletions("compatible", "restricted"))
	}
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Local image catalog and server state")
	fs.StringVar(&cfg.LogFile, "log-file", cfg.LogFile, "Server log file")
	_ = cmd.RegisterFlagCompletionFunc("runtime", completeRuntime)
	_ = cmd.MarkFlagDirname("data-dir")
	_ = cmd.MarkFlagFilename("log-file")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if hook == nil {
			if !cmd.HasParent() {
				return cmd.Help()
			}
			return errors.New("daemon operations are available only through the opensbx binary")
		}
		if cmd.Flags().Changed("snapshot-budget") {
			n, ok := quotaMiB(budget)
			if !ok {
				return errors.New("--snapshot-budget requires a positive whole MiB size, e.g. 10GiB")
			}
			cfg.SnapshotBudgetMiB = n
		}
		if err := cfg.Validate(); err != nil {
			if cmd.HasParent() {
				return fmt.Errorf("invalid %s options: %w", cmd.Name(), err)
			}
			return err
		}
		return hook(cfg, cmd.OutOrStdout())
	}
}

func newDaemonCommand(name string, cfg *config.Config, hook func(*config.Config, io.Writer) error) *cobra.Command {
	short := "Start the API/MCP daemon in the background"
	long := "Start the server in the background. No sandbox resource is selected; use sandbox start TARGET for resources."
	if name == "stop" {
		short = "Send a graceful shutdown to the daemon"
		long = "Send a graceful shutdown to the server for this data directory. Never interpreted as sandbox stop by argument count; use sandbox stop TARGET for resources."
	}
	cmd := &cobra.Command{Use: name, Short: short, Long: long, GroupID: "daemon", Args: cobra.NoArgs, Example: "  opensbx " + name + " --data-dir /path/to/state"}
	bindServerOptions(cmd, cfg, hook)
	return cmd
}
