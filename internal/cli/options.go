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
	"opensbx/models"
)

type options struct {
	dataDir                                     string
	template, snapshot, snapshotName            string
	snapshotPolicy                              *models.SnapshotPolicy
	yes, pruneDryRun                            bool
	workspace                                   workspaceOptions
	name, image                                 string
	tags                                        []string
	start, clearTags                            bool
	limit, cursor                               string
	interactive, tty                            bool
	addr, ttl, memory, cpus, cwd, input, signal string
	json, quiet, detach, follow                 bool
	ports, env, mounts                          []string
	security                                    models.SecurityOptions
	pids, storage, volumeSize                   *int64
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
	if spec.name == "restore" {
		fs.BoolVar(&o.yes, "yes", false, "Confirm restoration. "+restoreWarning)
	}
	if spec.name == "prune" {
		fs.BoolVar(&o.yes, "yes", false, "Confirm removal of eligible automatic snapshots")
		fs.BoolVar(&o.pruneDryRun, "dry-run", false, "Show eligible snapshots without removing them")
		cmd.MarkFlagsMutuallyExclusive("dry-run", "yes")
	}
	if spec.group == "volume" && spec.name == "create" {
		fs.String("size", "", "Volume quota, e.g. 5GiB (requires runtime support)")
	}
	if spec.group == "volume version" && spec.name == "create" {
		fs.StringVar(&o.name, "name", "", "Version name within this volume")
		_ = cmd.MarkFlagRequired("name")
	}
	if spec.acceptsImage() || spec.name == "ensure" {
		fs.StringArrayVar(&o.mounts, "mount", nil, "Mount VOLUME:/path or VOLUME@VERSION:/path:ro, repeatable (images only)")
		_ = cmd.RegisterFlagCompletionFunc("mount", mountCompletions)
	}
	if spec.createsSandbox() && spec.name != "ensure" && spec.name != "run" {
		fs.StringVar(&o.name, "name", "", "Lowercase DNS label outside the sbx- namespace (generated if omitted)")
	}
	if spec.group == "sandbox" {
		switch spec.name {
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
	if spec.acceptsImage() || spec.name == "restore" {
		source := "an image"
		if spec.name == "restore" {
			source = "a snapshot"
		}
		fs.StringVar(&o.template, "template", "", "Use a local version 1 YAML or JSON template specifying "+source)
		_ = cmd.MarkFlagFilename("template", "yaml", "yml", "json")
		if spec.name == "create" {
			o.workspace.bind(cmd)
		}
	}
	if spec.createsSandbox() {
		if spec.name != "run" {
			fs.StringArrayVar(&o.tags, "tag", nil, "Sandbox tag KEY=VALUE, repeatable (creation only)")
			fs.Bool("snapshot-on-stop", false, "Automatically snapshot the filesystem on stop or TTL expiry")
			fs.String("keep-last-snapshots", "", "Retain the latest `N` automatic snapshots (default 3; requires --snapshot-on-stop)")
			fs.String("snapshot-expiration", "", "Automatic snapshot lifetime in days or whole seconds, e.g. 7d or 12h (default 7d; requires --snapshot-on-stop)")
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

func (o *options) snapshotPolicyFlags(cmd *cobra.Command) error {
	fs := cmd.Flags()
	onStop, _ := fs.GetBool("snapshot-on-stop")
	if !onStop {
		if fs.Changed("keep-last-snapshots") || fs.Changed("snapshot-expiration") {
			return errors.New("--keep-last-snapshots and --snapshot-expiration require --snapshot-on-stop")
		}
		return nil
	}
	policy := &models.SnapshotPolicy{OnStop: true}
	if fs.Changed("keep-last-snapshots") {
		raw, _ := fs.GetString("keep-last-snapshots")
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return errors.New("--keep-last-snapshots requires a positive integer")
		}
		policy.KeepLast = n
	}
	if fs.Changed("snapshot-expiration") {
		raw, _ := fs.GetString("snapshot-expiration")
		d, err := snapshotExpiration(raw)
		if err != nil {
			return err
		}
		policy.ExpirationSeconds = int64(d / time.Second)
	}
	o.snapshotPolicy = policy
	return nil
}

func snapshotExpiration(raw string) (time.Duration, error) {
	const day = 24 * time.Hour
	invalid := errors.New("--snapshot-expiration requires a positive whole-second duration or whole days, e.g. 12h or 7d")
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil || n < 1 || n > math.MaxInt64/int64(day) {
			return 0, invalid
		}
		return time.Duration(n) * day, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d%time.Second != 0 {
		return 0, invalid
	}
	return d, nil
}

func (o *options) bindSecurity(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.StringVar(&o.security.Profile, "profile", "", "Isolation: compatible or restricted")
	fs.StringVar(&o.security.Network, "network", "", "Networking: default (runtime network) or none (loopback only)")
	fs.Bool("read-only", false, "Mount the root filesystem read-only")
	fs.Bool("drop-all-capabilities", false, "Drop all Linux capabilities")
	fs.Bool("no-new-privileges", false, "Prevent gaining privileges on exec")
	_ = cmd.RegisterFlagCompletionFunc("profile", fixedCompletions("compatible", "restricted"))
	_ = cmd.RegisterFlagCompletionFunc("network", fixedCompletions("default", "none"))
}

func (o *options) isolationFlags(cmd *cobra.Command) error {
	fs := cmd.Flags()
	if fs.Changed("profile") && o.security.Profile != "compatible" && o.security.Profile != "restricted" {
		return errors.New("--profile must be compatible or restricted")
	}
	if fs.Changed("network") && o.security.Network != "default" && o.security.Network != "none" {
		return errors.New("--network must be default or none")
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
		n, ok := quotaMiB(raw)
		if !ok {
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
	if len(o.ports) != 0 && (s.Network == "none" || restricted) {
		return errors.New("isolated networking cannot be combined with --port")
	}
	if o.storage != nil && (restricted || s.ReadOnly != nil && *s.ReadOnly) {
		return errors.New("read-only filesystem cannot be combined with storage")
	}
	disabled := func(v *bool) bool { return v != nil && !*v }
	if restricted && (s.Network != "" && s.Network != "none" || disabled(s.ReadOnly) || disabled(s.DropAllCapabilities) || disabled(s.NoNewPrivileges) || o.pids != nil && *o.pids > 128) {
		return errors.New("cannot relax the restricted profile")
	}
	return nil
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

func quotaMiB(value string) (int64, bool) {
	n, ok := sizeMiB(value)
	return n, ok && n >= 1 && n <= (1<<63-1)>>20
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
