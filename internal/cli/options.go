package cli

import (
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"opensbx/internal/config"
	"opensbx/internal/egress"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

type options struct {
	dataDir                                     string
	template, snapshot, snapshotName            string
	workspace                                   workspaceOptions
	name, image                                 string
	tags                                        []string
	start, clearTags                            bool
	limit, cursor                               string
	interactive, tty                            bool
	addr, ttl, memory, cpus, cwd, input, signal string
	json, quiet, detach, follow                 bool
	ports, env                                  []string
	security                                    models.SecurityOptions
	pids, storage                               *int64
}

func bindOptions(cmd *cobra.Command, spec commandSpec) *options {
	o := &options{}
	fs := cmd.Flags()
	fs.StringVar(&o.dataDir, "data-dir", config.DefaultDataDir(), "Local server directory for automatic authentication")
	_ = cmd.MarkFlagDirname("data-dir")
	if spec.createsSandbox() || spec.name == "renew" {
		fs.StringVar(&o.ttl, "ttl", "", "TTL duration in whole seconds, e.g. 15m")
	}
	if spec.group == "snapshot" && spec.name == "create" {
		fs.StringVar(&o.snapshotName, "name", "", "Snapshot name (1-64 characters; start with a letter or digit, then letters, digits, ., _ or -)")
	}
	if spec.group == "sandbox" {
		switch spec.name {
		case "create", "clone":
			fs.StringVar(&o.name, "name", "", "Lowercase DNS label outside the sbx- namespace (generated if omitted)")
		case "ensure":
			fs.StringVar(&o.image, "image", "", "Required local image")
			_ = cmd.MarkFlagRequired("image")
			fs.BoolVar(&o.start, "start", false, "Start a stopped sandbox when reusing it")
		case "list":
			fs.StringArrayVar(&o.tags, "tag", nil, "Filter by KEY=VALUE, repeatable (all must match)")
		case "tags":
			fs.StringArrayVar(&o.tags, "set", nil, "Replace all tags with these KEY=VALUE pairs, repeatable")
			fs.BoolVar(&o.clearTags, "clear", false, "Remove all tags")
			cmd.MarkFlagsMutuallyExclusive("set", "clear")
		}
	}
	if spec.acceptsImage() {
		fs.StringVar(&o.template, "template", "", "Create from a local version 1 YAML or JSON template instead of IMAGE")
		_ = cmd.MarkFlagFilename("template", "yaml", "yml", "json")
		if spec.name == "create" {
			fs.StringVar(&o.snapshot, "snapshot", "", "Restore an exact snapshot name or ID instead of IMAGE")
			o.workspace.bind(cmd)
			_ = cmd.RegisterFlagCompletionFunc("snapshot", snapshotCompletions)
		}
	}
	if spec.createsSandbox() {
		if spec.name != "run" {
			fs.StringArrayVar(&o.tags, "tag", nil, "Sandbox tag KEY=VALUE, repeatable (creation only)")
		}
		o.bindSecurity(cmd)
		fs.Int64("pids-limit", 0, "Maximum number of tasks, including threads")
		fs.String("storage", "", "Writable-layer quota, e.g. 2GiB (requires runtime support)")
		fs.StringArrayVarP(&o.ports, "port", "p", nil, "Guest port, repeatable (e.g. 3000 or 3000/tcp)")
		fs.StringVar(&o.memory, "memory", "", "Memory with explicit units: MiB/GiB or MB/GB; whole MiB required (Docker minimum: 6 MiB; Firecracker minimum: 128 MiB)")
		fs.StringVar(&o.cpus, "cpus", "", "CPU limit up to 4 (0 uses the source limit or server default). Docker minimum: 0.01. Apple Container and Firecracker require whole CPUs")
	}
	if spec.createsSandbox() || spec.name == "exec" {
		fs.StringArrayVarP(&o.env, "env", "e", nil, "Environment KEY=VALUE, repeatable (commas are literal)")
	}
	if spec.name == "exec" {
		fs.BoolVarP(&o.detach, "detach", "d", false, "Return command ID immediately")
	}
	if spec.name == "exec" || spec.name == "run" {
		fs.BoolVarP(&o.interactive, "interactive", "i", false, "Connect stdin to the guest")
		fs.BoolVarP(&o.tty, "tty", "t", false, "Allocate a pseudo-terminal (merges stderr into stdout)")
		fs.StringVar(&o.cwd, "cwd", "", "Guest working directory (Docker requires an existing absolute path)")
	}
	if spec.name == "logs" {
		fs.BoolVarP(&o.follow, "follow", "f", false, "Follow retained logs until stream closes")
	}
	if spec.group == "command" && spec.name == "list" {
		fs.StringVar(&o.limit, "limit", "", "Commands per page (1-200, default 50)")
		fs.StringVar(&o.cursor, "cursor", "", "Continue from next_cursor (50 commands unless --limit is set)")
	}
	if spec.group == "file" && spec.name == "write" {
		fs.StringVar(&o.input, "input", "", "Read UTF-8 text from local file instead of redirected stdin")
		_ = cmd.MarkFlagFilename("input")
	}
	if spec.name == "kill" {
		fs.StringVar(&o.signal, "signal", "TERM", "POSIX signal number or name (e.g. TERM, INT, KILL)")
		_ = cmd.RegisterFlagCompletionFunc("signal", fixedCompletions("TERM", "INT", "KILL", "HUP", "QUIT", "USR1", "USR2", "STOP", "CONT"))
	}
	return o
}

func (o *options) bindSecurity(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.StringVar(&o.security.Profile, "profile", "", "Isolation: compatible or restricted")
	fs.StringVar(&o.security.Network, "network", "", "Networking: default, none or allowlist (HTTP/HTTPS proxy with sandbox CA)")
	fs.StringArrayVar(&o.security.AllowDomains, "allow-domain", nil, "Allow an exact domain with --network allowlist (repeatable)")
	fs.StringArrayVar(&o.security.DenyDomains, "deny-domain", nil, "Deny an exact domain (repeatable)")
	fs.StringArrayVar(&o.security.AllowCIDRs, "allow-cidr", nil, "Allow literal public IPs in a CIDR (repeatable)")
	fs.StringArrayVar(&o.security.DenyCIDRs, "deny-cidr", nil, "Deny literal and resolved IPs in a CIDR (repeatable)")
	fs.Bool("read-only", false, "Mount the root filesystem read-only")
	fs.Bool("drop-all-capabilities", false, "Drop all Linux capabilities")
	fs.Bool("no-new-privileges", false, "Prevent gaining privileges on exec")
	_ = cmd.RegisterFlagCompletionFunc("profile", fixedCompletions("compatible", "restricted"))
	_ = cmd.RegisterFlagCompletionFunc("network", fixedCompletions("default", "none", "allowlist"))
}

func (o *options) isolationFlags(cmd *cobra.Command) error {
	fs := cmd.Flags()
	if fs.Changed("profile") && o.security.Profile != "compatible" && o.security.Profile != "restricted" {
		return errors.New("--profile must be compatible or restricted")
	}
	if fs.Changed("network") && o.security.Network != "default" && o.security.Network != "none" && o.security.Network != "allowlist" {
		return errors.New("--network must be default, none or allowlist")
	}
	for flag, field := range map[string]**bool{
		"read-only":             &o.security.ReadOnly,
		"drop-all-capabilities": &o.security.DropAllCapabilities,
		"no-new-privileges":     &o.security.NoNewPrivileges,
	} {
		if fs.Changed(flag) {
			v, _ := fs.GetBool(flag)
			*field = &v
		}
	}
	if fs.Changed("pids-limit") {
		n, err := fs.GetInt64("pids-limit")
		if err != nil || n < 1 || n > 1<<31-1 {
			return errors.New("--pids-limit must be between 1 and 2147483647")
		}
		o.pids = &n
	}
	if fs.Changed("storage") {
		raw, _ := fs.GetString("storage")
		n, ok := sizeMiB(raw)
		if !ok || n < 1 || n > (1<<63-1)>>20 {
			return errors.New("--storage requires explicit units and a positive whole MiB size, e.g. 2GiB")
		}
		o.storage = &n
	}
	return o.validateIsolation()
}

func (o *options) validateIsolation() error {
	s := o.security
	restricted := s.Profile == "restricted"
	if o.workspace.enabled() {
		if len(o.ports) != 0 {
			return errors.New("workspace creation cannot use --port during preparation")
		}
		if restricted || s.ReadOnly != nil && *s.ReadOnly {
			return errors.New("workspace creation requires a writable root filesystem")
		}
	}
	if len(o.ports) != 0 && (s.Network == "none" || s.Network == "allowlist" || restricted) {
		return errors.New("isolated networking cannot be combined with --port")
	}
	if o.storage != nil && (restricted || s.ReadOnly != nil && *s.ReadOnly) {
		return errors.New("read-only filesystem cannot be combined with storage")
	}
	disabled := func(v *bool) bool { return v != nil && !*v }
	if restricted && (s.Network != "" && s.Network != "none" || disabled(s.ReadOnly) || disabled(s.DropAllCapabilities) || disabled(s.NoNewPrivileges) || o.pids != nil && *o.pids > 128) {
		return errors.New("cannot relax the restricted profile")
	}
	_, err := egress.Normalize(s.Network, sandbox.NetworkRules{AllowDomains: s.AllowDomains, DenyDomains: s.DenyDomains, AllowCIDRs: s.AllowCIDRs, DenyCIDRs: s.DenyCIDRs, BlockPrivateNetworks: s.BlockPrivateNetworks})
	return err
}

func durationSeconds(value string, required bool) (int, error) {
	if value == "" && !required {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 || d%time.Second != 0 || required && d == 0 {
		return 0, errors.New("--ttl must be a nonnegative whole-second duration (renew requires > 0), e.g. 15m")
	}
	seconds := int64(d / time.Second)
	if uint64(seconds) > uint64(^uint(0)>>1) {
		return 0, errors.New("--ttl exceeds the supported integer range")
	}
	return int(seconds), nil
}

func memoryMiB(value string) (int64, error) {
	if n, ok := sizeMiB(value); ok && n <= 8192 {
		return n, nil
	}
	return 0, errors.New("--memory requires explicit units and an exact whole MiB from 0 to 8192 (e.g. 512MiB or 1GiB; MB/GB are decimal)")
}

func sizeMiB(value string) (int64, bool) {
	units := []struct {
		suffix string
		bytes  int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"GB", 1000000000}, {"MB", 1000000}, {"KB", 1000}, {"B", 1}}
	for _, unit := range units {
		if !strings.HasSuffix(value, unit.suffix) {
			continue
		}
		number, ok := new(big.Rat).SetString(strings.TrimSuffix(value, unit.suffix))
		if !ok || number.Sign() < 0 {
			break
		}
		number.Mul(number, big.NewRat(unit.bytes, 1<<20))
		if !number.IsInt() || !number.Num().IsInt64() {
			break
		}
		return number.Num().Int64(), true
	}
	return 0, false
}

func cpuLimit(value string) (float64, error) {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 4 {
		return 0, errors.New("--cpus must be a finite number from 0 to 4")
	}
	return n, nil
}

func environment(values []string) (map[string]string, error) {
	result := make(map[string]string)
	for _, value := range values {
		key, val, ok := strings.Cut(value, "=")
		if !ok || key == "" || strings.ContainsRune(value, 0) {
			return nil, errors.New("--env must be KEY=VALUE with a nonempty key and no NUL")
		}
		result[key] = val
	}
	return result, nil
}

func signalNumber(value string) (int, error) {
	name := strings.TrimPrefix(strings.ToUpper(value), "SIG")
	names := map[string]int{"HUP": 1, "INT": 2, "QUIT": 3, "ILL": 4, "TRAP": 5, "ABRT": 6, "BUS": 7, "FPE": 8, "KILL": 9, "USR1": 10, "SEGV": 11, "USR2": 12, "PIPE": 13, "ALRM": 14, "TERM": 15, "CHLD": 17, "CONT": 18, "STOP": 19, "TSTP": 20, "TTIN": 21, "TTOU": 22, "URG": 23, "XCPU": 24, "XFSZ": 25, "VTALRM": 26, "PROF": 27, "WINCH": 28, "IO": 29, "SYS": 31}
	if n, ok := names[name]; ok {
		return n, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 64 {
		return 0, errors.New("--signal must be a familiar POSIX name or number from 1 to 64")
	}
	return n, nil
}
