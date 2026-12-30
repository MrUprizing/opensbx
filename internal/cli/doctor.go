package cli

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/config"
	"opensbx/internal/doctor"
	"opensbx/models"

	"github.com/spf13/cobra"
)

func newDoctorCommand(streams streams) *cobra.Command {
	cmd := &cobra.Command{
		Use: "doctor", Short: "Run read-only local and server diagnostics",
		Long:    "Check local prerequisites, data directory state, server health and authenticated runtime capabilities. Checks are bounded and never start a service, pull an image or modify local state.",
		GroupID: "daemon", Annotations: map[string]string{"management": "true"}, Args: cobra.NoArgs,
		Example: "  opensbx doctor --runtime docker --data-dir ~/.local/share/opensbx\n  opensbx doctor --json",
	}
	cmd.Flags().String("runtime", "docker", "Expected runtime: "+runtimeChoices)
	cmd.Flags().String("data-dir", config.DefaultDataDir(), "Local image catalog and server state")
	_ = cmd.RegisterFlagCompletionFunc("runtime", completeRuntime)
	_ = cmd.MarkFlagDirname("data-dir")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
			return fmt.Errorf("--quiet is not supported for doctor")
		}
		runtimeName, _ := cmd.Flags().GetString("runtime")
		dataDir, _ := cmd.Flags().GetString("data-dir")
		addr, _ := cmd.Flags().GetString("addr")
		asJSON, _ := cmd.Flags().GetBool("json")
		version := "dev"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			version = info.Main.Version
		}
		report := doctor.Local(cmd.Context(), doctor.Options{Runtime: runtimeName, DataDir: dataDir, Version: version})
		appendServerChecks(cmd.Context(), &report, addr, dataDir, runtimeName)
		var err error
		if asJSON {
			err = report.WriteJSON(streams.out)
		} else {
			err = report.WriteText(streams.out)
		}
		if err != nil {
			return err
		}
		if report.Failed() {
			return &ExitError{Code: 1}
		}
		return nil
	}
	return cmd
}

func appendServerChecks(ctx context.Context, report *doctor.Report, addr, dataDir, expectedRuntime string) {
	api, err := client.NewLocal(addr, os.Getenv("API_KEY"), dataDir)
	if err != nil {
		report.Add("server-health", doctor.Fail, "cannot prepare local client", "check --addr and management key permissions in --data-dir")
		report.Add("protected-access", doctor.Skipped, "endpoint not queried", "")
		return
	}
	defer api.Close()

	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var health struct {
		Status string `json:"status"`
	}
	if err := api.Request(checkCtx, http.MethodGet, "/v1/health", nil, &health); err != nil {
		if strings.Contains(err.Error(), "HTTP 503") {
			report.Add("server-health", doctor.Fail, "server reports unhealthy", "inspect daemon logs and runtime availability")
		} else {
			report.Add("server-health", doctor.Skipped, "server is offline or health check failed", "")
		}
	} else if health.Status != "healthy" {
		report.Add("server-health", doctor.Fail, "server reports "+health.Status, "inspect daemon logs and runtime availability")
	} else {
		report.Add("server-health", doctor.Pass, health.Status, "")
	}

	var capabilities models.CapabilitiesResponse
	err = api.Request(checkCtx, http.MethodGet, "/v1/capabilities", nil, &capabilities)
	if err != nil {
		message, fix := "authenticated capabilities unavailable", "start the daemon with the selected runtime"
		if strings.Contains(err.Error(), "HTTP 401") {
			report.Add("protected-access", doctor.Fail, "protected endpoint rejected credentials", "match the daemon's --data-dir and check any API_KEY override")
			return
		}
		if strings.Contains(err.Error(), "HTTP 404") {
			message, fix = "daemon does not expose the capabilities endpoint", "restart with a version that supports /v1/capabilities"
			report.Add("protected-access", doctor.Warning, message, fix)
			return
		}
		report.Add("protected-access", doctor.Warning, message, fix)
		return
	}
	report.Add("protected-access", doctor.Pass, "authenticated capabilities endpoint reachable", "")
	if summary := capabilities.Recovery; summary != nil {
		status, fix := doctor.Pass, ""
		if summary.Retrying > 0 {
			status, fix = doctor.Warning, "check sandbox events and daemon logs for failed recovery attempts"
		}
		report.Add("recovery", status, fmt.Sprintf("pending=%d retrying=%d oldest=%ds", summary.Pending, summary.Retrying, summary.OldestAgeSeconds), fix)
	}
	if capabilities.Runtime != "" && capabilities.Runtime != expectedRuntime {
		report.Add("runtime-match", doctor.Fail, fmt.Sprintf("daemon uses %s; expected %s", capabilities.Runtime, expectedRuntime), "select the daemon's runtime or restart it with --runtime "+expectedRuntime)
	} else if capabilities.Runtime != "" {
		report.Add("runtime-match", doctor.Pass, "daemon runtime matches "+expectedRuntime, "")
	} else {
		report.Add("runtime-match", doctor.Warning, "daemon did not report its runtime", "")
	}
	platform := strings.Trim(strings.Join([]string{capabilities.Platform.OS, capabilities.Platform.Architecture, capabilities.Platform.Variant}, "/"), "/")
	available := capabilities.Availability
	report.Add("server-capabilities", doctor.Pass, fmt.Sprintf("runtime=%s version=%s platform=%s profile=%s snapshots=%t volumes=%t volume_quota=%t volume_versions=%t",
		capabilities.Runtime, capabilities.Version, platform, capabilities.Profile, available.Snapshots, available.Volumes, available.VolumeQuota, available.VolumeVersions), "")
	if capabilities.Isolation == "" {
		report.Add("server-isolation", doctor.Warning, "daemon did not report its selected isolation", "")
	} else {
		report.Add("server-isolation", doctor.Pass, "daemon selected isolation="+capabilities.Isolation, "")
	}
	if capabilities.Security.PIDs {
		report.Add("security-pids", doctor.Pass, "PID limits are supported", "")
	} else {
		report.Add("security-pids", doctor.Warning, "PID limits are not supported by this runtime", "use Docker with a runtime configuration that supports PID limits")
	}
	if capabilities.Security.Storage {
		report.Add("security-storage", doctor.Pass, "writable storage limits are supported", "")
	} else {
		report.Add("security-storage", doctor.Warning, "writable storage limits are not supported by this runtime", "use Docker with overlay2 on XFS project quotas")
	}
}
