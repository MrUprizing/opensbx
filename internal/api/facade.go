package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"opensbx/internal/sandbox"
	"opensbx/models"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// facade is the REST/MCP anti-corruption boundary. JSON DTOs never enter the
// application/runtime contracts, and opaque native handles never enter DTOs.
type facade struct{ app sandbox.Application }

// Keep transport-specific diagnostics while enforcing the same bounds.
type limitViolation struct{ rest, mcp string }

func checkCreateLimits(timeout int, resources *models.ResourceLimits) *limitViolation {
	const memory = "resources.memory must be between 0 and 8192"
	const cpus = "resources.cpus must be between 0 and 4.0"
	switch {
	case timeout < 0:
		return &limitViolation{"timeout must be >= 0", "timeout must be >= 0"}
	case resources == nil:
		return nil
	case resources.Memory < 0:
		return &limitViolation{"resources.memory must be >= 0", memory}
	case resources.Memory > 8192:
		return &limitViolation{"resources.memory must be <= 8192 (8GB)", memory}
	case resources.CPUs < 0:
		return &limitViolation{"resources.cpus must be >= 0", cpus}
	case resources.CPUs > 4:
		return &limitViolation{"resources.cpus must be <= 4.0", cpus}
	}
	return nil
}

func (f *facade) Ping(ctx context.Context) error { return f.app.Ping(ctx) }
func duration(seconds int) (time.Duration, error) {
	if seconds < 0 || int64(seconds) > math.MaxInt64/int64(time.Second) {
		return 0, fmt.Errorf("%w: invalid timeout", sandbox.ErrInvalidInput)
	}
	return time.Duration(seconds) * time.Second, nil
}
func imageOptions(req models.CreateSandboxRequest) (sandbox.CreateOptions, error) {
	if strings.TrimSpace(req.Image) == "" {
		return sandbox.CreateOptions{}, fmt.Errorf("%w: image is required", sandbox.ErrInvalidInput)
	}
	if violation := checkCreateLimits(req.Timeout, req.Resources); violation != nil {
		return sandbox.CreateOptions{}, fmt.Errorf("%w: %s", sandbox.ErrInvalidInput, violation.rest)
	}
	return creationOptions(req)
}

func (f *facade) Create(ctx context.Context, req models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
	opts, err := imageOptions(req)
	if err != nil {
		return models.CreateSandboxResponse{}, err
	}
	return createdDTO(f.app.Create(ctx, opts))
}

func (f *facade) ResolveTarget(ctx context.Context, target string) (models.SandboxMatches, error) {
	app, ok := f.app.(sandbox.IdentityService)
	if !ok {
		return models.SandboxMatches{}, sandbox.ErrUnsupported
	}
	matches, err := app.ResolveTarget(ctx, target)
	if err != nil {
		return models.SandboxMatches{}, err
	}
	result := models.SandboxMatches{Sandboxes: make([]models.SandboxIdentity, len(matches))}
	for i, match := range matches {
		result.Sandboxes[i] = models.SandboxIdentity{ID: string(match.ID), Name: match.Name}
	}
	return result, nil
}

func (f *facade) Ensure(ctx context.Context, req models.EnsureSandboxRequest) (models.CreateSandboxResponse, error) {
	if req.Name == "" {
		return models.CreateSandboxResponse{}, fmt.Errorf("%w: name is required", sandbox.ErrInvalidInput)
	}
	opts, err := imageOptions(models.CreateSandboxRequest{SandboxOptions: req.SandboxOptions, Name: req.Name, Tags: req.Tags})
	if err != nil {
		return models.CreateSandboxResponse{}, err
	}
	app, ok := f.app.(sandbox.IdentityService)
	if !ok {
		return models.CreateSandboxResponse{}, sandbox.ErrUnsupported
	}
	return createdDTO(app.Ensure(ctx, opts, req.Start))
}

func createdDTO(x sandbox.Created, err error) (models.CreateSandboxResponse, error) {
	return models.CreateSandboxResponse{
		Action: x.Action,
		CreatedSandbox: models.CreatedSandbox{
			ID: string(x.ID), Name: x.Name, Image: x.Image, State: x.State,
			Ports: sandbox.PortStrings(x.Ports), URL: x.URL, Tags: tagsDTO(x.Tags),
		},
	}, err
}

func tagsDTO(tags map[string]string) map[string]string {
	if tags == nil {
		return map[string]string{}
	}
	return tags
}

func (f *facade) SetTags(ctx context.Context, id string, req models.SandboxTags) (models.SandboxTags, error) {
	if id == "" || req.Tags == nil {
		return models.SandboxTags{}, fmt.Errorf("%w: id and tags are required", sandbox.ErrInvalidInput)
	}
	if err := sandbox.ValidateTags(req.Tags); err != nil {
		return models.SandboxTags{}, err
	}
	app, ok := f.app.(sandbox.IdentityService)
	if !ok {
		return models.SandboxTags{}, sandbox.ErrUnsupported
	}
	return req, app.SetTags(ctx, sandbox.SandboxID(id), req.Tags)
}

func creationOptions(req models.CreateSandboxRequest) (sandbox.CreateOptions, error) {
	if req.Name != "" {
		if err := sandbox.ValidateName(req.Name); err != nil {
			return sandbox.CreateOptions{}, err
		}
	}
	if err := sandbox.ValidateTags(req.Tags); err != nil {
		return sandbox.CreateOptions{}, err
	}
	ports, err := sandbox.ParsePorts(req.Ports)
	if err != nil {
		return sandbox.CreateOptions{}, fmt.Errorf("%w: %v", sandbox.ErrInvalidInput, err)
	}
	timeout, err := duration(req.Timeout)
	if err != nil {
		return sandbox.CreateOptions{}, err
	}
	resources := sandbox.ResourceLimits{}
	security := securityOptions(req.Security)
	if req.Resources != nil {
		resources = sandbox.ResourceLimits{MemoryMB: req.Resources.Memory, CPUs: req.Resources.CPUs}
		security.PIDs, security.StorageMiB = req.Resources.PIDs, req.Resources.StorageMiB
	}
	var mounts []sandbox.Mount
	for _, m := range req.Mounts {
		mounts = append(mounts, sandbox.Mount{Volume: m.Volume, Version: m.Version, Destination: m.Destination, ReadOnly: m.ReadOnly})
	}
	var policy sandbox.SnapshotPolicy
	if p := req.SnapshotPolicy; p != nil {
		if !p.OnStop || p.KeepLast < 0 || p.ExpirationSeconds < 0 || p.ExpirationSeconds > math.MaxInt64/int64(time.Second) {
			return sandbox.CreateOptions{}, fmt.Errorf("%w: invalid snapshot policy", sandbox.ErrInvalidInput)
		}
		policy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: p.KeepLast, Expiration: time.Duration(p.ExpirationSeconds) * time.Second}
	}
	return sandbox.CreateOptions{SnapshotPolicy: policy, Mounts: mounts, Name: req.Name, Tags: req.Tags, Security: security, Image: req.Image, Ports: ports, Timeout: timeout, Resources: resources, Env: req.Env}, nil
}

func securityOptions(v *models.SecurityOptions) sandbox.SecurityOptions {
	if v == nil {
		return sandbox.SecurityOptions{}
	}
	return sandbox.SecurityOptions{Profile: v.Profile, Network: v.Network, ReadOnly: v.ReadOnly, DropAllCapabilities: v.DropAllCapabilities, NoNewPrivileges: v.NoNewPrivileges}
}

func summary(x sandbox.Summary) models.SandboxSummary {
	return models.SandboxSummary{ID: string(x.ID), Name: x.Name, Image: string(x.Image), Status: x.Status, State: x.State, Ports: sandbox.PortStrings(x.Ports), ExpiresAt: x.ExpiresAt, URL: x.URL, Tags: tagsDTO(x.Tags)}
}
func (f *facade) list(ctx context.Context, display bool, filters map[string]string) ([]models.SandboxSummary, error) {
	var items []sandbox.Summary
	var err error
	if filters == nil {
		items, err = f.app.List(ctx)
	} else {
		if err := sandbox.ValidateTags(filters); err != nil {
			return nil, err
		}
		app, ok := f.app.(sandbox.IdentityService)
		if !ok {
			return nil, sandbox.ErrUnsupported
		}
		items, err = app.ListFiltered(ctx, filters)
	}
	if err != nil {
		return nil, err
	}
	out := make([]models.SandboxSummary, 0, len(items))
	for _, item := range items {
		row := summary(item)
		if display {
			row.ImageRef = item.ImageRef
		}
		out = append(out, row)
	}
	return out, nil
}
func (f *facade) Inspect(ctx context.Context, id string) (models.SandboxDetail, error) {
	x, err := f.app.Inspect(ctx, sandbox.SandboxID(id))
	detail := models.SandboxDetail{ID: string(x.ID), Name: x.Name, Image: string(x.Image), Status: x.Status, Running: x.Running, Ports: sandbox.PortStrings(x.Ports), Resources: models.ResourceLimits{Memory: x.Resources.MemoryMB, CPUs: x.Resources.CPUs}, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt, ExpiresAt: x.ExpiresAt, URL: x.URL, Tags: tagsDTO(x.Tags)}
	detail.ParentSnapshotID, detail.ClonedFrom = string(x.ParentSnapshotID), string(x.ClonedFrom)
	if m := x.Metadata; m.CreatedAt != nil {
		detail.CreatedAt, detail.LastStartedAt, detail.LastStoppedAt = m.CreatedAt, m.LastStartedAt, m.LastStoppedAt
		detail.StopReason, detail.SourceType = m.StopReason, m.SourceType
		detail.InitialResources = &models.ResourceLimits{CPUs: m.InitialResources.CPUs, Memory: m.InitialResources.MemoryMB}
		detail.InitialTTLSeconds, detail.ProvisioningDurationMS, detail.Prewarmed = m.InitialTTLSeconds, m.ProvisioningDurationMS, m.Prewarmed
		detail.Activity = &models.SandboxActivity{
			ActiveTimeMS: m.Activity.ActiveTimeMS, PeakMemoryBytes: m.Activity.PeakMemoryBytes,
			Commands: m.Activity.Commands, FailedCommands: m.Activity.FailedCommands,
		}
		if w := m.Workspace; w.Destination != "" {
			detail.Workspace = &models.WorkspaceMetadata{Commit: w.Commit, Destination: w.Destination, SizeBytes: w.SizeBytes, Digest: w.Digest}
		}
	}
	if p := x.SnapshotPolicy; p.OnStop {
		detail.SnapshotPolicy = &models.SnapshotPolicy{OnStop: true, KeepLast: p.KeepLast, ExpirationSeconds: int64(p.Expiration / time.Second)}
		detail.SnapshotStatus, detail.SnapshotTrigger = x.SnapshotStatus, x.SnapshotTrigger
		detail.LastSnapshotID, detail.SnapshotError = string(x.LastSnapshotID), x.SnapshotError
	}
	if x.Security != nil {
		policy := securityDTO(*x.Security, &detail.Resources)
		detail.Security = &policy
	}
	for _, m := range x.Mounts {
		detail.Mounts = append(detail.Mounts, models.Mount{Volume: m.Volume, Version: m.Version, Destination: m.Destination, ReadOnly: m.ReadOnly})
	}
	return detail, err
}

func securityDTO(p sandbox.SecurityPolicy, resources *models.ResourceLimits) models.SecurityPolicy {
	if p.PIDs > 0 {
		resources.PIDs = &p.PIDs
	}
	if p.StorageMiB > 0 {
		resources.StorageMiB = &p.StorageMiB
	}
	return models.SecurityPolicy{Version: p.Version, Profile: p.Profile, Network: p.Network, ReadOnly: p.ReadOnly, DropAllCapabilities: p.DropAllCapabilities, NoNewPrivileges: p.NoNewPrivileges, TmpMiB: p.TmpMiB}
}
func restart(x sandbox.Started, err error) (models.RestartResponse, error) {
	return models.RestartResponse{Status: x.Status, Ports: sandbox.PortStrings(x.Ports), ExpiresAt: x.ExpiresAt}, err
}
func (f *facade) Start(ctx context.Context, id string) (models.RestartResponse, error) {
	return restart(f.app.Start(ctx, sandbox.SandboxID(id)))
}
func (f *facade) Restart(ctx context.Context, id string) (models.RestartResponse, error) {
	return restart(f.app.Restart(ctx, sandbox.SandboxID(id)))
}
func (f *facade) Stop(ctx context.Context, id string) error {
	return f.app.Stop(ctx, sandbox.SandboxID(id))
}
func (f *facade) Remove(ctx context.Context, id string) error {
	return f.app.Remove(ctx, sandbox.SandboxID(id))
}
func (f *facade) Pause(ctx context.Context, id string) error {
	return f.app.Pause(ctx, sandbox.SandboxID(id))
}
func (f *facade) Resume(ctx context.Context, id string) error {
	return f.app.Resume(ctx, sandbox.SandboxID(id))
}
func (f *facade) RenewExpiration(ctx context.Context, id string, seconds int) error {
	d, err := duration(seconds)
	if err != nil {
		return err
	}
	return f.app.RenewExpiration(ctx, sandbox.SandboxID(id), d)
}
func (f *facade) GetNetwork(ctx context.Context, id string) (models.SandboxNetwork, error) {
	x, err := f.app.GetNetwork(ctx, sandbox.SandboxID(id))
	out := models.SandboxNetwork{MainPort: x.Main.String(), PortsMap: map[string]string{}}
	for _, p := range x.Ports {
		out.PortsMap[p.Guest.String()] = strconv.Itoa(int(p.Host))
	}
	return out, err
}
func (f *facade) Stats(ctx context.Context, id string) (models.SandboxStats, error) {
	x, err := f.app.Stats(ctx, sandbox.SandboxID(id))
	return models.SandboxStats{CPU: x.CPU, Memory: models.MemoryUsage{Usage: x.Memory.Usage, Limit: x.Memory.Limit, Percent: x.Memory.Percent}, PIDs: x.PIDs}, err
}
func commandDTO(x sandbox.Command, err error) (models.CommandDetail, error) {
	return models.CommandDetail{ID: string(x.ID), SandboxID: string(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd,
		ExitCode: x.ExitCode, Unobserved: x.Unobserved, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (f *facade) ExecCommand(ctx context.Context, id string, req models.ExecCommandRequest) (models.CommandDetail, error) {
	// Wait echoes command metadata with JSON escaping. Reserve the longest
	// runtime ID (20 hex-encoded bytes) and terminal fields before dispatch,
	// even for detached commands that may be observed later.
	terminal := models.CommandDetail{
		ID: "cmd_" + strings.Repeat("0", 40), SandboxID: id,
		Name: req.Command, Args: req.Args, Cwd: req.Cwd,
		StartedAt: math.MaxInt64, FinishedAt: new(int64(math.MaxInt64)), ExitCode: new(255),
	}
	frame, err := json.Marshal(models.CommandResponse{Command: terminal})
	if err != nil || len(frame) > models.MaxStreamFrameBytes {
		return models.CommandDetail{}, fmt.Errorf("%w: encoded command status exceeds the 1 MiB wait record limit", sandbox.ErrInvalidInput)
	}
	return commandDTO(f.app.ExecCommand(ctx, sandbox.SandboxID(id), sandbox.ProcessRequest{Command: req.Command, Args: req.Args, Cwd: req.Cwd, Env: req.Env}))
}
func (f *facade) GetCommand(ctx context.Context, id, cmd string) (models.CommandDetail, error) {
	return commandDTO(f.app.GetCommand(ctx, sandbox.SandboxID(id), sandbox.CommandID(cmd)))
}
func (f *facade) ListCommands(ctx context.Context, id string, limit *int, cursor *string) (models.CommandListResponse, error) {
	page, err := commandPage(id, limit, cursor)
	if err != nil {
		return models.CommandListResponse{}, err
	}
	items, next, err := f.app.ListCommands(ctx, sandbox.SandboxID(id), page)
	if err != nil {
		return models.CommandListResponse{}, err
	}
	out := models.CommandListResponse{Commands: make([]models.CommandDetail, 0, len(items))}
	for _, item := range items {
		x, _ := commandDTO(item, nil)
		out.Commands = append(out.Commands, x)
	}
	if next != nil {
		out.NextCursor = commandCursor{SandboxID: id, StartedAt: next.StartedAt, ID: next.ID}.encode()
	}
	return out, nil
}
func (f *facade) KillCommand(ctx context.Context, id, cmd string, signal int) (models.CommandDetail, error) {
	return commandDTO(f.app.KillCommand(ctx, sandbox.SandboxID(id), sandbox.CommandID(cmd), signal))
}
func (f *facade) WaitCommand(ctx context.Context, id, cmd string) (models.CommandDetail, error) {
	return commandDTO(f.app.WaitCommand(ctx, sandbox.SandboxID(id), sandbox.CommandID(cmd)))
}
func (f *facade) GetCommandLogs(ctx context.Context, id, cmd string) (models.CommandLogsResponse, error) {
	x, err := f.app.GetCommandLogs(ctx, sandbox.SandboxID(id), sandbox.CommandID(cmd))
	if err == nil && (!utf8.ValidString(x.Stdout) || !utf8.ValidString(x.Stderr)) {
		return models.CommandLogsResponse{}, errCommandEncoding
	}
	return models.CommandLogsResponse{Stdout: x.Stdout, Stderr: x.Stderr, ExitCode: x.ExitCode}, err
}
func (f *facade) StreamCommandLogs(ctx context.Context, id, cmd string) (io.ReadCloser, io.ReadCloser, error) {
	return f.app.StreamCommandLogs(ctx, sandbox.SandboxID(id), sandbox.CommandID(cmd))
}
func (f *facade) ReadFile(ctx context.Context, id, path string) (string, error) {
	content, err := f.app.ReadFile(ctx, sandbox.SandboxID(id), path)
	if err == nil && !utf8.ValidString(content) {
		return "", encodingError("file content is not UTF-8; use a binary file transfer")
	}
	return content, err
}
func (f *facade) WriteFile(ctx context.Context, id, path, content string) error {
	return f.app.WriteFile(ctx, sandbox.SandboxID(id), path, content)
}
func (f *facade) DeleteFile(ctx context.Context, id, path string) error {
	return f.app.DeleteFile(ctx, sandbox.SandboxID(id), path)
}
func (f *facade) ListDir(ctx context.Context, id, path string) (string, error) {
	content, err := f.app.ListDir(ctx, sandbox.SandboxID(id), path)
	if err == nil && !utf8.ValidString(content) {
		return "", encodingError("directory listing is not UTF-8")
	}
	return content, err
}
func (f *facade) PullImage(ctx context.Context, ref string) error { return f.app.PullImage(ctx, ref) }
func (f *facade) RemoveImage(ctx context.Context, ref string, force bool) error {
	return f.app.RemoveImage(ctx, ref, force)
}
func (f *facade) ListImages(ctx context.Context) ([]models.ImageSummary, error) {
	items, err := f.app.ListImages(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.ImageSummary, 0, len(items))
	for _, x := range items {
		out = append(out, models.ImageSummary{ID: string(x.ID), Tags: x.Tags, Size: x.Size})
	}
	return out, nil
}
func (f *facade) InspectImage(ctx context.Context, ref string) (models.ImageDetail, error) {
	x, err := f.app.InspectImage(ctx, ref)
	return models.ImageDetail{ID: string(x.ID), Tags: x.Tags, Size: x.Size, Created: x.Created, Architecture: x.Architecture, OS: x.OS}, err
}
