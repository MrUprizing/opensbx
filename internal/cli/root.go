package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"opensbx/internal/client/resourceid"
	"opensbx/internal/config"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
	"opensbx/internal/terminaltext"

	"github.com/spf13/cobra"
)

// ServerHooks keep daemon/runtime construction in the binary, not in the CLI.
type ServerHooks struct {
	Foreground func(*config.Config, io.Writer) error
	Start      func(*config.Config, io.Writer) error
	Stop       func(*config.Config, io.Writer) error
}

type streams struct {
	in          io.Reader
	out, stderr io.Writer
}

// Execute builds fresh Cobra nodes and flag bindings for every invocation.
func Execute(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer, hooks ServerHooks) error {
	output := &checkedOutput{Writer: out}
	root := newRoot(streams{in, output, stderr}, hooks, completionAfterSeparator(args))
	if err := guardSeparator(root, args); err != nil {
		return err
	}
	// Cobra falls back to os.Args when passed a nil slice.
	root.SetArgs(append([]string{}, args...))
	if err := root.ExecuteContext(ctx); err != nil {
		return err
	}
	return output.Err
}

func newRoot(io streams, hooks ServerHooks, afterSeparator bool) *cobra.Command {
	root := &cobra.Command{
		Use: "opensbx", Short: "Disposable local sandboxes",
		Long:         "OpenSBX runs disposable local sandboxes. Management uses loopback HTTP; no automatic server startup, image pull or remote mode. The CLI authenticates automatically. API_KEY overrides the local key. No arguments runs the foreground server.",
		SilenceUsage: true, SilenceErrors: true, Args: cobra.NoArgs,
		Example: "  opensbx image pull node:22\n  opensbx start\n  opensbx create node:22 --port 3000 --ttl 15m\n  opensbx exec SANDBOX -- node --version",
	}
	root.SetIn(io.in)
	root.SetOut(io.out)
	root.SetErr(terminaltext.LayoutWriter(io.stderr))
	cfg := config.Defaults()
	root.PersistentFlags().StringVar(&cfg.Addr, "addr", cfg.Addr, "Loopback API host:port (ADDR)")
	root.PersistentFlags().Bool("json", false, "Structured management output")
	root.PersistentFlags().BoolP("quiet", "q", false, "IDs only: create, clone, sandbox ensure/list, snapshot restore, snapshot or volume create/ls (including versions) or detached exec")
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddGroup(&cobra.Group{ID: "common", Title: "Common commands:"}, &cobra.Group{ID: "resources", Title: "Resource groups:"}, &cobra.Group{ID: "daemon", Title: "Daemon commands:"}, &cobra.Group{ID: "other", Title: "Other commands:"})
	root.SetHelpCommandGroupID("other")
	// Use the native grouped/default template, with a compact first usage line.
	root.SetUsageTemplate(strings.Replace(root.UsageTemplate(), "Usage:{{if .Runnable}}\n  ", "Usage:{{if .Runnable}} ", 1))
	nativeHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		out := cmd.OutOrStdout()
		cmd.SetOut(terminaltext.LayoutWriter(out))
		defer cmd.SetOut(out)
		nativeHelp(cmd, args)
	})
	bindServerOptions(root, cfg, hooks.Foreground)
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Annotations["management"] != "true" {
			return rejectManagementOutput(cmd)
		}
		return nil
	}
	groups := map[string]*cobra.Command{}
	for _, name := range []string{"sandbox", "snapshot", "volume", "command", "file"} {
		group := &cobra.Command{Use: name, Short: "Manage " + name + " resources", GroupID: "resources", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }, Long: "Manage " + name + " resources. TARGET is an exact name, full ID or unique ID prefix; ambiguity is an error."}
		if name == "snapshot" {
			group.Long += " SNAPSHOT requires an exact snapshot name or ID. Restore with opensbx snapshot restore SNAPSHOT --yes. " + restoreWarning
		}
		if name == "volume" {
			group.Long = "Manage persistent volumes by exact name or ID. A zero size_mib means no quota was requested; zero capacity_mib means no known fixed capacity."
			group.Example = "  opensbx volume create npm-cache\n  opensbx create node:22 --mount npm-cache:/root/.npm"
			versions := &cobra.Command{Use: "version", Short: "Manage immutable volume versions", Args: cobra.NoArgs,
				Example: "  opensbx volume version create npm-cache --name stable\n  opensbx run node:22 --mount npm-cache@stable:/cache:ro -- ls /cache",
				RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
			group.AddCommand(versions)
			groups["volume version"] = versions
		}
		groups[name] = group
		root.AddCommand(group)
	}
	for _, spec := range commands {
		leaf := newLeaf(spec, spec.name, io, afterSeparator)
		if spec.group == "" {
			leaf.GroupID = "other"
			root.AddCommand(leaf)
		} else {
			leaf.Example = leafExample(spec, spec.group+" "+spec.name)
			groups[spec.group].AddCommand(leaf)
		}
		if spec.alias != "" {
			alias := newLeaf(spec, spec.alias, io, afterSeparator)
			alias.GroupID = "common"
			root.AddCommand(alias)
		}
	}
	image := images.NewCommand(cfg.DataDir)
	image.GroupID = "resources"
	root.AddCommand(image)
	templates := newTemplateCommand(io)
	templates.GroupID = "resources"
	root.AddCommand(templates, newDoctorCommand(io), newWarmCommand(io))
	root.AddCommand(newDaemonCommand("start", cfg, hooks.Start), newDaemonCommand("stop", cfg, hooks.Stop), newCompletionCommand(root))
	return root
}

func newLeaf(spec commandSpec, name string, io streams, afterSeparator bool) *cobra.Command {
	acceptsTemplate := spec.acceptsImage() || spec.name == "restore"
	executes := spec.name == "exec" || spec.name == "run"
	cmd := &cobra.Command{
		Use: strings.TrimSpace(name + " " + spec.usage), Short: spec.description,
		Annotations: map[string]string{"management": "true"},
		Example:     leafExample(spec, name),
		Args: func(cmd *cobra.Command, args []string) error {
			if acceptsTemplate || executes {
				n := len(args)
				if executes {
					n = cmd.ArgsLenAtDash()
					if n < 0 || len(args) <= n || args[n] == "" {
						return fmt.Errorf("%s requires %s; flags need values before the separator", name, spec.usage)
					}
				}
				if acceptsTemplate && cmd.Flags().Changed("template") {
					if n != 0 {
						return errors.New("--template PATH cannot be combined with a positional source")
					}
					return nil
				}
				if n != 1 {
					return fmt.Errorf("%s requires %s", name, spec.usage)
				}
				return nil
			}
			return cobra.RangeArgs(spec.min, spec.max)(cmd, args)
		},
	}
	o := bindOptions(cmd, spec)
	const inheritance = " Resource limits and isolation settings default to the source. Isolation cannot be weakened. Supply --port and --env explicitly; port mappings and environment variables are not copied."
	if spec.group == "sandbox" && spec.name == "create" {
		cmd.Long = spec.description + " Image defaults: 1 CPU, 1 GiB memory, 15-minute TTL. Limits: 4 CPUs and 8 GiB. Image pulls are explicit; no runtime/server is started by create." +
			"\n\nWith IMAGE, use one of --copy, --git or --tarball to populate a new directory. This requires a writable root filesystem and no published ports." +
			"\n\nTemplates must specify an image. Use snapshot restore for snapshot templates."
	}
	if spec.name == "clone" {
		cmd.Long = spec.description + inheritance
	}
	if spec.name == "restore" {
		cmd.Long = spec.description + " " + restoreWarning + " Confirm with --yes. Templates must specify a snapshot." + inheritance
	}
	if spec.name == "ensure" {
		cmd.Long = spec.description + " The image, mounts, snapshot policy and effective security policy must match on reuse. Tags, ports, CPUs, memory, TTL and environment variables apply only on creation. Images must already be local."
	}
	if spec.group == "snapshot" || spec.isVolume() {
		switch spec.name {
		case "ls":
			cmd.Aliases = []string{"list"}
		case "rm":
			cmd.Aliases = []string{"remove"}
		}
	}
	if executes {
		cmd.DisableFlagsInUseLine = true
		cmd.Long = spec.description + " Foreground streams stdout/stderr and returns the confirmed guest exit code. --json captures at most 8 MiB total. Everything after literal -- is guest argv, not CLI flags."
		if spec.name == "exec" {
			cmd.Long += " --quiet requires --detach."
		} else {
			cmd.Long += " Templates must specify an image; use snapshot restore for snapshots."
		}
	}
	cmd.ValidArgsFunction = resourceCompletions(spec, afterSeparator)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		// An omitted flag can select stdin or inherit a template value.
		// An explicitly empty path or limit must never trigger those defaults.
		for _, name := range []string{"input", "ttl", "memory", "cpus", "limit", "cursor"} {
			if flag := cmd.Flags().Lookup(name); flag != nil && flag.Changed && flag.Value.String() == "" {
				return fmt.Errorf("--%s requires a nonempty value", name)
			}
		}
		var program []string
		if executes {
			dash := cmd.ArgsLenAtDash()
			program = args[dash:]
			args = args[:dash]
		}
		if spec.name == "restore" && !o.yes {
			return errors.New("snapshot restore requires --yes: snapshot files may contain secrets")
		}
		if spec.name == "prune" && !o.pruneDryRun && !o.yes {
			return errors.New("snapshot prune requires --dry-run to preview or --yes to remove automatic snapshots")
		}
		if spec.group == "snapshot" && spec.name == "create" && cmd.Flags().Changed("name") {
			if err := resourceid.ValidateSnapshot(o.snapshotName); err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("size") {
			raw, _ := cmd.Flags().GetString("size")
			n, ok := quotaMiB(raw)
			if !ok {
				return errors.New("--size requires explicit units and a positive whole MiB size, e.g. 5GiB")
			}
			o.volumeSize = &n
		}
		if spec.createsSandbox() {
			if spec.group == "sandbox" && spec.name == "create" {
				if err := o.workspace.validate(cmd, args); err != nil {
					return err
				}
			}
			if spec.name == "ensure" {
				o.name = args[0]
				if strings.TrimSpace(o.image) == "" {
					return errors.New("--image requires a nonempty image")
				}
			}
			if spec.name == "ensure" || cmd.Flags().Changed("name") {
				if err := sandbox.ValidateName(o.name); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("template") {
				image, err := applyTemplate(cmd, o.template, o)
				if err != nil {
					return err
				}
				if spec.name == "restore" && o.snapshot == "" {
					return errors.New("snapshot restore requires a template specifying a snapshot")
				}
				if spec.acceptsImage() && image == "" {
					return fmt.Errorf("%s requires an image; use snapshot restore --template PATH --yes for a snapshot template", name)
				}
				o.image = image
			} else if spec.name == "restore" {
				o.snapshot = args[0]
				if err := resourceid.ValidateSnapshot(o.snapshot); err != nil {
					return err
				}
			} else if spec.acceptsImage() {
				o.image = args[0]
			}
			if spec.name != "run" {
				if err := o.snapshotPolicyFlags(cmd); err != nil {
					return err
				}
			}
			if err := o.isolationFlags(cmd); err != nil {
				return err
			}
		}
		o.addr, _ = cmd.Flags().GetString("addr")
		o.json, _ = cmd.Flags().GetBool("json")
		o.quiet, _ = cmd.Flags().GetBool("quiet")
		return runOperation(cmd.Context(), spec, args, program, o, io.in, io.out, io.stderr)
	}
	return cmd
}

func leafExample(spec commandSpec, name string) string {
	path := name
	if spec.group == "command" && spec.name == "list" {
		return "  opensbx command list TARGET --limit 50 --json\n  opensbx command list TARGET --cursor NEXT_CURSOR"
	}
	switch spec.name {
	case "create":
		switch spec.group {
		case "volume":
			return "  opensbx volume create npm-cache --size 5GiB"
		case "volume version":
			return "  opensbx volume version create npm-cache --name stable"
		case "snapshot":
			return "  opensbx " + path + " TARGET --name base"
		}
		return "  opensbx " + path + " node:22 --port 3000 --ttl 15m --memory 1GiB --cpus 2" +
			"\n  opensbx " + path + " node:22 --mount npm-cache:/root/.npm" +
			"\n  opensbx " + path + " node:22 --copy . --dry-run" +
			"\n  opensbx " + path + " node:22 --snapshot-on-stop --keep-last-snapshots 3 --snapshot-expiration 7d"
	case "restore":
		return "  opensbx snapshot restore base --yes --port 3000\n  opensbx snapshot restore --template opensbx.yaml --yes"
	case "prune":
		return "  opensbx snapshot prune --dry-run\n  opensbx snapshot prune --yes"
	case "clone":
		return "  opensbx " + path + " TARGET --ttl 15m --memory 1GiB"
	case "ensure":
		return "  opensbx " + path + " dev --image node:22 --tag project=web --start"
	case "tags":
		return "  opensbx " + path + " dev\n  opensbx " + path + " dev --set project=web --set env=test\n  opensbx " + path + " dev --clear"
	case "exec":
		return "  opensbx " + path + " TARGET -- node --version\n  opensbx " + path + " TARGET --detach --quiet -- node server.js\n  opensbx " + path + " -it TARGET -- sh"
	case "run":
		return "  opensbx " + path + " node:22-alpine -- node --version\n  opensbx " + path + " -it --template opensbx.yaml -- sh"
	case "push":
		return "  opensbx file push TARGET ./project /workspace"
	case "pull":
		return "  opensbx file pull TARGET /workspace/dist ./dist"
	case "logs":
		return "  opensbx " + path + " TARGET COMMAND_ID --follow"
	case "renew":
		return "  opensbx " + path + " TARGET --ttl 30m"
	case "kill":
		return "  opensbx " + path + " TARGET COMMAND_ID --signal TERM"
	}
	if spec.group == "file" {
		if spec.name == "write" {
			return "  printf 'hello' | opensbx file write TARGET /tmp/message.txt\n  opensbx file write TARGET /tmp/script.js --input ./script.js"
		}
		return "  opensbx " + path + " TARGET /tmp"
	}
	return "  opensbx " + strings.TrimSpace(path+" "+spec.usage)
}

func rejectManagementOutput(cmd *cobra.Command) error {
	for _, name := range []string{"json", "quiet"} {
		if value, _ := cmd.Flags().GetBool(name); value {
			return fmt.Errorf("--%s is a management option, not supported for %s", name, cmd.CommandPath())
		}
	}
	return nil
}
