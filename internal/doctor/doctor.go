// Package doctor gathers bounded, read-only diagnostics for an OpenSBX install.
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"opensbx/internal/firecracker/probe"
	"opensbx/internal/terminaltext"
)

type Status string

const (
	Pass    Status = "pass"
	Warning Status = "warning"
	Fail    Status = "fail"
	Skipped Status = "skipped"
)

type Check struct {
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

type Report struct {
	Version  string  `json:"version"`
	Runtime  string  `json:"runtime"`
	Platform string  `json:"platform"`
	Checks   []Check `json:"checks"`
}

type Options struct {
	Runtime, DataDir, LegacyDB, Version string
}

// Add records an individual result; order is deliberately caller-controlled.
func (r *Report) Add(name string, status Status, message, fix string) {
	r.Checks = append(r.Checks, Check{Name: name, Status: status, Message: message, Fix: fix})
}

func (r Report) Failed() bool {
	for _, check := range r.Checks {
		if check.Status == Fail {
			return true
		}
	}
	return false
}

func (r Report) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func (r Report) WriteText(w io.Writer) error {
	for _, check := range r.Checks {
		if _, err := fmt.Fprintf(w, "%-7s %-18s %s\n",
			terminaltext.Escape(strings.ToUpper(string(check.Status)), false),
			terminaltext.Escape(check.Name, false), terminaltext.Escape(check.Message, false)); err != nil {
			return err
		}
		if check.Fix != "" {
			if _, err := fmt.Fprintf(w, "        fix: %s\n", terminaltext.Escape(check.Fix, false)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Local performs diagnostics that are meaningful without a running daemon.
func Local(ctx context.Context, opts Options) Report {
	if opts.Runtime == "" {
		opts.Runtime = "docker"
	}
	if opts.DataDir == "" {
		opts.DataDir = filepath.Join(homeDir(), ".local", "share", "opensbx")
	}
	r := Report{Version: opts.Version, Runtime: opts.Runtime, Platform: runtime.GOOS + "/" + runtime.GOARCH, Checks: []Check{}}
	r.Add("host", Pass, r.Platform, "")

	runtimeCheck(ctx, &r)
	dataDirCheck(&r, opts.DataDir)
	legacyCheck(&r, opts.Runtime, opts.LegacyDB)
	catalogCheck(&r, opts.DataDir)
	return r
}

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}

func runtimeCheck(ctx context.Context, r *Report) {
	switch r.Runtime {
	case "docker":
		dockerCheck(ctx, r)
	case "firecracker":
		firecrackerCheck(ctx, r, probe.Check)
	case "container":
		appleHostCheck(ctx, r)
	default:
		r.Add("runtime", Fail, "unsupported runtime "+r.Runtime, "select docker, container or firecracker")
	}
}

func appleHostCheck(ctx context.Context, r *Report) {
	if r.Platform != "darwin/arm64" {
		r.Add("runtime-host", Fail, "Apple container requires Apple Silicon macOS", "use Docker or run on Apple Silicon macOS 26+")
		return
	}
	output, err := runLocal(ctx, "sw_vers", "-productVersion")
	if err != nil {
		r.Add("host-version", Warning, "could not determine macOS version", "Apple container requires macOS 26+")
	} else {
		version := strings.TrimSpace(string(output))
		major := 0
		_, _ = fmt.Sscanf(version, "%d", &major)
		if major < 26 {
			r.Add("host-version", Fail, "macOS "+version+" is below the required 26", "upgrade to macOS 26 or use Docker")
		} else {
			r.Add("host-version", Pass, "macOS "+version, "")
		}
	}
	appleContainerCheck(ctx, r)
}

func dataDirCheck(r *Report, path string) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			r.Add("data-dir", Warning, "directory does not exist yet", "create it when starting the daemon; doctor did not create it")
			return
		}
		r.Add("data-dir", Fail, "cannot inspect directory", "check path and permissions")
		return
	}
	if !info.IsDir() {
		r.Add("data-dir", Fail, "path is not a directory", "choose a directory with --data-dir")
		return
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		r.Add("data-dir", Warning, "directory is accessible by group/other", "restrict permissions to the owning user (0700)")
	} else {
		r.Add("data-dir", Pass, "directory exists", "")
	}
	free, err := freeDisk(path)
	diskCheck(r, free, err)
}

func diskCheck(r *Report, free uint64, err error) {
	if err != nil {
		r.Add("disk", Warning, "free space unavailable", "")
		return
	}
	if free < 512<<20 {
		r.Add("disk", Warning, fmt.Sprintf("%d MiB available", free>>20), "free at least 512 MiB for the image catalog and runtime state")
	} else {
		r.Add("disk", Pass, fmt.Sprintf("%d MiB available", free>>20), "")
	}
}

func legacyCheck(r *Report, selected, explicit string) {
	if explicit != "" {
		if selected == "firecracker" {
			r.Add("legacy-db", Fail, "Firecracker does not support --legacy-db", "omit --legacy-db or select the original runtime for this database")
			return
		}
		info, err := os.Stat(explicit)
		if err != nil || !info.Mode().IsRegular() {
			r.Add("legacy-db", Fail, "explicit legacy database is missing or not a regular file", "check --legacy-db and back up the database")
			return
		}
		expected := "sandbox.db"
		if selected == "container" {
			expected = "sandbox-container.db"
		}
		if filepath.Base(explicit) != expected {
			r.Add("legacy-db", Fail, "legacy database filename does not match runtime "+selected, "select the original runtime for this database")
			return
		}
		r.Add("legacy-db", Warning, "explicit legacy database selected; contents were not opened", "confirm the selected runtime matches the database before daemon startup")
		return
	}
	for _, path := range []string{"sandbox.db", "sandbox-container.db"} {
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() {
			r.Add("legacy-db", Warning, "legacy database detected at "+path, "stop the old service, back it up, and explicitly pass --legacy-db with its original runtime")
			return
		}
	}
	r.Add("legacy-db", Pass, "no legacy database found in the current directory", "")
}

func catalogCheck(r *Report, dataDir string) {
	path := filepath.Join(dataDir, "images", "catalog.json")
	if _, err := os.Stat(path); err == nil {
		r.Add("catalog", Pass, "image catalog exists", "")
	} else if os.IsNotExist(err) {
		r.Add("catalog", Warning, "image catalog is not initialized", "pull/import images explicitly after starting the service")
	} else {
		r.Add("catalog", Warning, "image catalog cannot be inspected", "check data directory permissions")
	}
}
