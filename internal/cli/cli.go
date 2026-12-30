// Package cli translates local command-line operations into loopback HTTP requests.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"opensbx/internal/client"
	"opensbx/internal/sandbox"
	"opensbx/internal/terminaltext"
	"opensbx/models"
)

type commandSpec struct {
	group, name, alias, usage, description string
	min, max                               int
}

func (s commandSpec) acceptsImage() bool {
	return s.group == "sandbox" && (s.name == "create" || s.name == "run")
}

func (s commandSpec) createsSandbox() bool {
	return s.acceptsImage() || s.name == "clone" || s.name == "ensure"
}

func (s commandSpec) isVolume() bool {
	return s.group == "volume" || s.group == "volume version"
}

func (s commandSpec) supportsQuiet() bool {
	return s.name == "create" || s.name == "clone" || s.name == "ensure" || s.name == "exec" ||
		s.group == "sandbox" && s.name == "list" || s.name == "ls"
}

var commands = []commandSpec{
	{"sandbox", "run", "run", "IMAGE [options] -- PROGRAM ARGS...", "Run once in an ephemeral sandbox and remove it on exit.", 1, 1},
	{"sandbox", "create", "create", "IMAGE | --snapshot SNAPSHOT | --template PATH", "Create a sandbox from a local image or snapshot.", 0, 1},
	{"sandbox", "ensure", "", "NAME --image IMAGE [--start]", "Create a named sandbox or reuse a matching one.", 1, 1},
	{"sandbox", "clone", "clone", "TARGET", "Create a sandbox from a stopped sandbox.", 1, 1},
	{"snapshot", "create", "", "TARGET [--name NAME]", "Save a stopped sandbox's filesystem as a snapshot.", 1, 1},
	{"snapshot", "ls", "", "", "List snapshots.", 0, 0},
	{"snapshot", "tree", "", "", "Show snapshot ancestry and source sandboxes.", 0, 0},
	{"snapshot", "prune", "", "--dry-run | --yes", "Preview or remove automatic snapshots under the retention policy.", 0, 0},
	{"snapshot", "inspect", "", "SNAPSHOT", "Inspect a snapshot by exact name or ID.", 1, 1},
	{"snapshot", "rm", "", "SNAPSHOT", "Remove a snapshot by exact name or ID.", 1, 1},
	{"volume", "create", "", "NAME [--size SIZE]", "Create a persistent volume with an optional quota.", 1, 1},
	{"volume", "ls", "", "", "List volumes and their quotas and capacities.", 0, 0},
	{"volume", "inspect", "", "NAME", "Inspect a volume by exact name or ID.", 1, 1},
	{"volume", "rm", "", "NAME", "Remove a volume by exact name or ID.", 1, 1},
	{"volume version", "create", "", "VOLUME --name NAME", "Save an immutable version of a volume.", 1, 1},
	{"volume version", "ls", "", "VOLUME", "List versions of a volume.", 1, 1},
	{"volume version", "inspect", "", "VOLUME VERSION", "Inspect a version by exact name or ID.", 2, 2},
	{"volume version", "rm", "", "VOLUME VERSION", "Remove a version by exact name or ID.", 2, 2},
	{"sandbox", "list", "ls", "", "List owned sandboxes.", 0, 0},
	{"sandbox", "inspect", "inspect", "TARGET", "Inspect by exact name, full ID or unique ID prefix.", 1, 1},
	{"sandbox", "events", "", "TARGET", "Show the latest 128 lifecycle events and pending recovery work.", 1, 1},
	{"sandbox", "tags", "", "TARGET [--set KEY=VALUE ... | --clear]", "View, replace or clear all tags on a sandbox.", 1, 1},
	{"command", "exec", "exec", "TARGET [options] -- PROGRAM ARGS...", "Run in the foreground, or return immediately with --detach.", 1, 1},
	{"command", "logs", "logs", "TARGET COMMAND_ID [--follow]", "Read retained command logs; snapshot by default.", 2, 2},
	{"sandbox", "remove", "rm", "TARGET", "Remove an owned sandbox regardless of state.", 1, 1},
	{"sandbox", "start", "", "TARGET", "Start a sandbox, not the daemon.", 1, 1},
	{"sandbox", "stop", "", "TARGET", "Stop a sandbox, not the daemon.", 1, 1},
	{"sandbox", "restart", "", "TARGET", "Restart a sandbox.", 1, 1},
	{"sandbox", "pause", "", "TARGET", "Pause sandbox processes (runtime support required).", 1, 1},
	{"sandbox", "resume", "", "TARGET", "Resume sandbox processes.", 1, 1},
	{"sandbox", "renew", "", "TARGET --ttl DURATION", "Renew the server-owned expiration deadline.", 1, 1},
	{"sandbox", "stats", "", "TARGET", "Read a resource usage snapshot.", 1, 1},
	{"sandbox", "network", "", "TARGET", "Read proxy and loopback port mappings.", 1, 1},
	{"command", "list", "", "TARGET", "List command history within a sandbox.", 1, 1},
	{"command", "inspect", "", "TARGET COMMAND_ID", "Inspect an exact command ID.", 2, 2},
	{"command", "wait", "", "TARGET COMMAND_ID", "Wait for a confirmed exit code; interruption only detaches.", 2, 2},
	{"command", "kill", "", "TARGET COMMAND_ID [--signal TERM]", "Signal only the selected, verified guest process.", 2, 2},
	{"file", "read", "", "TARGET PATH", "Read UTF-8 text without adding a newline.", 2, 2},
	{"file", "push", "", "TARGET LOCAL GUEST", "Copy a file or directory into a sandbox.", 3, 3},
	{"file", "pull", "", "TARGET GUEST LOCAL", "Copy a file or directory out of a sandbox.", 3, 3},
	{"file", "write", "", "TARGET PATH [--input LOCAL_PATH]", "Write exact UTF-8 text from redirected stdin or a local file.", 2, 2},
	{"file", "list", "", "TARGET [PATH]", "List a guest directory (default /).", 1, 2},
	{"file", "remove", "", "TARGET PATH", "Remove a guest file or directory using backend semantics.", 2, 2},
	{"", "health", "", "", "Check the configured local server and runtime.", 0, 0},
}

// ExitError carries a guest or interrupt exit status without printing a fake runtime error.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// runOperation handles already-parsed/validated resource arguments. Both root
// shortcuts and grouped Cobra leaves call this same operation.
func runOperation(ctx context.Context, spec commandSpec, pos, program []string, o *options, in io.Reader, out, stderr io.Writer) error {
	if o.quiet && !spec.supportsQuiet() {
		return errors.New("--quiet is supported only for create, clone, sandbox ensure/list, snapshot or volume create/ls (including versions) and detached exec")
	}
	if o.json && o.quiet {
		return errors.New("--json and --quiet are incompatible")
	}
	if o.follow && o.json {
		return errors.New("--json and --follow are incompatible; use a JSON snapshot or follow raw text")
	}
	if (o.tty || o.interactive) && (o.json || o.detach || o.quiet) {
		return errors.New("interactive sessions cannot use --json, --detach or --quiet")
	}
	if spec.name == "exec" && (len(program) == 0 || program[0] == "") {
		return errors.New("exec requires -- PROGRAM ARGS... (everything after -- is passed unchanged)")
	}
	if o.quiet && spec.name == "exec" && !o.detach {
		return errors.New("exec --quiet requires --detach")
	}
	// Validate local inputs before making any management request.
	if o.limit != "" {
		n, err := strconv.ParseUint(o.limit, 10, 16)
		if err != nil || n < 1 || n > sandbox.MaxCommandPageSize {
			return fmt.Errorf("--limit must be an integer between 1 and %d", sandbox.MaxCommandPageSize)
		}
	}
	ttl, err := durationSeconds(o.ttl, spec.name == "renew")
	if err != nil {
		return err
	}
	var resources *models.ResourceLimits
	if o.memory != "" || o.cpus != "" || o.pids != nil || o.storage != nil {
		resources = &models.ResourceLimits{PIDs: o.pids, StorageMiB: o.storage}
		if o.memory != "" {
			resources.Memory, err = memoryMiB(o.memory)
			if err != nil {
				return err
			}
		}
		if o.cpus != "" {
			resources.CPUs, err = cpuLimit(o.cpus)
			if err != nil {
				return err
			}
		}
	}
	env, err := environment(o.env)
	if err != nil {
		return err
	}
	tags, err := sandbox.ParseTags(o.tags)
	if err != nil {
		return err
	}
	if o.clearTags {
		tags = map[string]string{}
	}
	for _, port := range o.ports {
		number, proto, hasProtocol := strings.Cut(port, "/")
		n, err := strconv.ParseUint(number, 10, 16)
		if err != nil || n == 0 || hasProtocol && proto != "tcp" && proto != "udp" {
			return errors.New("--port must be a guest port from 1 to 65535, optionally /tcp or /udp")
		}
	}
	var sig int
	if spec.name == "kill" {
		sig, err = signalNumber(o.signal)
		if err != nil {
			return err
		}
	}
	var text string
	if spec.group == "file" && len(pos) > 1 {
		guest := pos[1]
		if spec.name == "push" {
			guest = pos[2]
		}
		if !utf8.ValidString(guest) {
			return errors.New("guest path must be valid UTF-8")
		}
		if spec.name == "write" {
			text, err = readText(in, o.input)
			if err != nil {
				return err
			}
		}
	}
	mounts, err := o.parseMounts()
	if err != nil {
		return err
	}
	if o.workspace.dryRun {
		if o.quiet {
			return errors.New("--dry-run does not create a sandbox ID for --quiet")
		}
		return o.workspace.preview(ctx, out, o.json, mounts)
	}
	c, err := client.NewLocal(o.addr, os.Getenv("API_KEY"), o.dataDir)
	if err != nil {
		return err
	}
	defer c.Close()
	if spec.group == "" {
		var value any
		if err := c.Request(ctx, "GET", client.Path("health"), nil, &value); err != nil {
			return err
		}
		return output(out, value, o.json)
	}
	if spec.isVolume() {
		return volume(ctx, c, spec, pos, o, out)
	}
	if spec.createsSandbox() {
		var security *models.SecurityOptions
		if o.security != (models.SecurityOptions{}) {
			security = &o.security
		}
		if spec.name == "clone" || o.snapshot != "" {
			req := models.RestoreRequest{Name: o.name, Tags: tags, Ports: o.ports, Timeout: ttl, Resources: resources, Env: o.env, Security: security, SnapshotPolicy: o.snapshotPolicy}
			var value models.CreateSandboxResponse
			if o.snapshot != "" {
				if _, err := fmt.Fprintln(stderr, "Warning:", restoreWarning); err != nil {
					return err
				}
				req.Confirm = true
				value, err = c.RestoreSnapshot(ctx, o.snapshot, req)
			} else {
				id, resolveErr := c.Resolve(ctx, pos[0])
				if resolveErr != nil {
					return resolveErr
				}
				value, err = c.CloneSandbox(ctx, id, req)
			}
			if err != nil {
				return err
			}
			return created(out, value.ID, value, o)
		}
		req := models.SandboxOptions{Image: o.image, Ports: o.ports, Timeout: ttl, Resources: resources, Env: o.env, Security: security, Mounts: mounts, SnapshotPolicy: o.snapshotPolicy}
		var value models.CreateSandboxResponse
		switch spec.name {
		case "run":
			exec := models.ExecCommandRequest{Command: program[0], Args: program[1:], Cwd: o.cwd}
			if o.interactive || o.tty {
				return terminal(ctx, c, "", &req, exec, o, in, out, stderr)
			}
			return runOnce(ctx, c, models.RunRequest{Sandbox: req, Exec: exec}, o.json, out, stderr)
		case "ensure":
			value, err = c.EnsureSandbox(ctx, models.EnsureSandboxRequest{SandboxOptions: req, Name: o.name, Tags: tags, Start: o.start})
		default:
			create := models.CreateSandboxRequest{SandboxOptions: req, Name: o.name, Tags: tags}
			if o.workspace.enabled() {
				value, err = o.workspace.create(ctx, c, create)
			} else {
				value, err = c.CreateSandbox(ctx, create)
			}
		}
		if err != nil {
			return err
		}
		return created(out, value.ID, value, o)
	}
	if spec.group == "snapshot" {
		return snapshot(ctx, c, spec.name, pos, o, out)
	}
	if spec.group == "sandbox" && spec.name == "list" {
		display := !o.json && !o.quiet && terminaltext.IsTTY(out)
		value, err := c.ListSandboxes(ctx, o.tags, display)
		if err != nil {
			return err
		}
		if display {
			return sandboxTable(out, value.Sandboxes)
		}
		if o.json {
			return output(out, value, true)
		}
		for _, item := range value.Sandboxes {
			var err error
			if o.quiet {
				_, err = fmt.Fprintln(out, terminaltext.Escape(item.ID, false))
			} else {
				_, err = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", terminaltext.Escape(item.ID, false), terminaltext.Escape(item.Name, false), terminaltext.Escape(item.Image, false), terminaltext.Escape(item.Status, false), terminaltext.Escape(item.URL, false))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	id, err := c.Resolve(ctx, pos[0])
	if err != nil {
		return err
	}
	if spec.name == "tags" {
		var result models.SandboxTags
		if tags == nil {
			result, err = c.SandboxTags(ctx, id)
		} else {
			result, err = c.ReplaceSandboxTags(ctx, id, tags)
		}
		if err != nil {
			return err
		}
		if len(result.Tags) == 0 && !o.json {
			_, err = fmt.Fprintln(out, "tags: {}")
			return err
		}
		return output(out, result, o.json)
	}
	base := client.Path("sandboxes", id)
	if spec.group == "sandbox" && spec.name == "events" {
		var history models.SandboxEvents
		if err := c.Request(ctx, http.MethodGet, base+"/events", nil, &history); err != nil {
			return err
		}
		if o.json {
			return output(out, history, true)
		}
		rows := make([][]string, 0, len(history.Events))
		for _, e := range history.Events {
			duration := "-"
			if e.DurationMS != nil {
				duration = fmt.Sprintf("%dms", *e.DurationMS)
			}
			rows = append(rows, []string{e.OccurredAt.Format(time.RFC3339), e.Type, e.Reason, duration, e.SnapshotID})
		}
		if p := history.Pending; p != nil {
			rows = append(rows, []string{p.CreatedAt.Format(time.RFC3339), "pending: " + p.Kind, fmt.Sprintf("%d retries %s", p.RetryCount, p.LastErrorCode), "-", ""})
		}
		return terminaltext.Table(out, []string{"TIME", "EVENT", "REASON", "DURATION", "SNAPSHOT"}, rows)
	}
	if o.interactive || o.tty {
		req := models.ExecCommandRequest{Command: program[0], Args: program[1:], Cwd: o.cwd, Env: env}
		return terminal(ctx, c, id, nil, req, o, in, out, stderr)
	}
	if spec.group == "file" && (spec.name == "push" || spec.name == "pull") {
		return transferFiles(ctx, c, spec.name, id, pos, o.json, out, stderr)
	}
	if spec.group == "command" {
		return command(ctx, c, spec.name, id, pos, program, env, sig, o, out, stderr)
	}
	var method, path string
	var body any
	if spec.group == "file" {
		guestPath := "/"
		if len(pos) > 1 {
			guestPath = pos[1]
		}
		path = base + "/files"
		if spec.name == "list" {
			path += "/list"
		}
		path += "?" + url.Values{"path": {guestPath}}.Encode()
		switch spec.name {
		case "read", "list":
			method = "GET"
		case "write":
			method = "PUT"
			body = models.FileWriteRequest{Content: text}
		case "remove":
			method = "DELETE"
		}
	} else {
		path = base
		method = "POST"
		switch spec.name {
		case "inspect":
			method = "GET"
		case "remove":
			method = "DELETE"
		case "stats", "network":
			method = "GET"
			path += "/" + spec.name
		case "renew":
			path += "/renew-expiration"
			body = models.RenewExpirationRequest{Timeout: ttl}
		default:
			path += "/" + spec.name
		}
	}
	var result any
	if spec.name == "stats" && !o.json && terminaltext.IsTTY(out) {
		var stats models.SandboxStats
		if err := c.Request(ctx, method, path, body, &stats); err != nil {
			return err
		}
		return terminaltext.Table(out, []string{"CPU", "MEMORY / LIMIT", "MEMORY", "PIDS"}, [][]string{{
			fmt.Sprintf("%.1f%%", stats.CPU), terminaltext.Bytes(stats.Memory.Usage) + " / " + terminaltext.Bytes(stats.Memory.Limit),
			fmt.Sprintf("%.1f%%", stats.Memory.Percent), fmt.Sprint(stats.PIDs),
		}})
	}
	if err := c.Request(ctx, method, path, body, &result); err != nil {
		return err
	}
	if spec.group == "file" && !o.json && (spec.name == "read" || spec.name == "list") {
		key := "content"
		if spec.name == "list" {
			key = "output"
		}
		value, ok := result.(map[string]any)
		if !ok {
			return errors.New("invalid file response")
		}
		data, ok := value[key].(string)
		if !ok {
			return errors.New("file response is missing text")
		}
		if spec.name == "list" {
			data = terminaltext.Escape(data, true)
		}
		_, err := io.WriteString(out, data)
		return err
	}
	if method == http.MethodDelete {
		if spec.group == "file" {
			result = map[string]string{"path": pos[1], "status": "removed"}
		} else {
			result = map[string]string{"id": id, "status": "removed"}
		}
	}
	return output(out, result, o.json)
}

func readText(in io.Reader, input string) (string, error) {
	if input != "" {
		file, err := os.Open(input)
		if err != nil {
			return "", fmt.Errorf("--input: %w", err)
		}
		defer file.Close()
		in = file
	} else if file, ok := in.(*os.File); ok && (isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd())) {
		return "", errors.New("file write requires redirected UTF-8 stdin or --input PATH; example: printf 'hello' | opensbx file write TARGET /work/file")
	}
	data, err := io.ReadAll(io.LimitReader(in, models.MaxRequestBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > models.MaxRequestBytes {
		return "", errors.New("file write exceeds the 1 MiB management request limit")
	}
	if !utf8.Valid(data) {
		return "", errors.New("file write accepts UTF-8 text only, not arbitrary binary data")
	}
	return string(data), nil
}

func created(out io.Writer, id string, value any, o *options) error {
	if o.quiet {
		_, err := fmt.Fprintln(out, terminaltext.Escape(id, false))
		return err
	}
	return output(out, value, o.json)
}

func output(out io.Writer, value any, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(value)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var object any
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	return human(out, object, "")
}

func human(out io.Writer, value any, indent string) error {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if _, err := fmt.Fprintf(out, "%s%s: ", indent, terminaltext.Escape(key, false)); err != nil {
				return err
			}
			switch v[key].(type) {
			case map[string]any, []any:
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
				if err := human(out, v[key], indent+"  "); err != nil {
					return err
				}
			default:
				if _, err := fmt.Fprintln(out, terminaltext.Escape(fmt.Sprint(v[key]), false)); err != nil {
					return err
				}
			}
		}
		return nil
	case []any:
		for _, item := range v {
			if err := human(out, item, indent); err != nil {
				return err
			}
		}
		return nil
	default:
		_, err := fmt.Fprintf(out, "%s%s\n", indent, terminaltext.Escape(fmt.Sprint(value), false))
		return err
	}
}
