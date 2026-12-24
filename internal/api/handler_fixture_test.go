package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"opensbx/internal/api"
	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

// stub implements sandbox.Application for testing without a native runtime.
// Each field is an optional function — set only what the test needs, leave the rest nil.
// If a nil method is called unexpectedly the test will panic, making the gap obvious.
type stub struct {
	ping              func() error
	list              func() ([]models.SandboxSummary, error)
	create            func(models.CreateSandboxRequest) (models.CreateSandboxResponse, error)
	inspect           func(string) (models.SandboxDetail, error)
	start             func(string) (models.RestartResponse, error)
	stop              func(string) error
	restart           func(string) (models.RestartResponse, error)
	getNetwork        func(string) (models.SandboxNetwork, error)
	remove            func(string) error
	pause             func(string) error
	resume            func(string) error
	renewExpiration   func(string, int) error
	execCommand       func(string, models.ExecCommandRequest) (models.CommandDetail, error)
	getCommand        func(string, string) (models.CommandDetail, error)
	listCommands      func(string) ([]models.CommandDetail, error)
	killCommand       func(string, string, int) (models.CommandDetail, error)
	streamCommandLogs func(string, string) (io.ReadCloser, io.ReadCloser, error)
	getCommandLogs    func(string, string) (models.CommandLogsResponse, error)
	waitCommand       func(string, string) (models.CommandDetail, error)
	stats             func(string) (models.SandboxStats, error)
	readFile          func(string, string) (string, error)
	writeFile         func(string, string, string) error
	deleteFile        func(string, string) error
	listDir           func(string, string) (string, error)
	pullImage         func(string) error
	removeImage       func(string, bool) error
	inspectImage      func(string) (models.ImageDetail, error)
	listImages        func() ([]models.ImageSummary, error)
}

func (s *stub) Ping(_ context.Context) error {
	if s.ping != nil {
		return s.ping()
	}
	return nil
}
func (s *stub) List(_ context.Context) ([]models.SandboxSummary, error) {
	return s.list()
}
func (s *stub) Create(_ context.Context, r models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
	return s.create(r)
}
func (s *stub) Inspect(_ context.Context, id string) (models.SandboxDetail, error) {
	return s.inspect(id)
}
func (s *stub) Start(_ context.Context, id string) (models.RestartResponse, error) {
	if s.start != nil {
		return s.start(id)
	}
	return models.RestartResponse{}, nil
}
func (s *stub) Stop(_ context.Context, id string) error { return s.stop(id) }
func (s *stub) Restart(_ context.Context, id string) (models.RestartResponse, error) {
	return s.restart(id)
}
func (s *stub) GetNetwork(_ context.Context, id string) (models.SandboxNetwork, error) {
	if s.getNetwork != nil {
		return s.getNetwork(id)
	}
	return models.SandboxNetwork{}, nil
}
func (s *stub) Remove(_ context.Context, id string) error { return s.remove(id) }
func (s *stub) Pause(_ context.Context, id string) error  { return s.pause(id) }
func (s *stub) Resume(_ context.Context, id string) error { return s.resume(id) }
func (s *stub) RenewExpiration(_ context.Context, id string, timeout int) error {
	return s.renewExpiration(id, timeout)
}
func (s *stub) ExecCommand(_ context.Context, sandboxID string, req models.ExecCommandRequest) (models.CommandDetail, error) {
	if s.execCommand != nil {
		return s.execCommand(sandboxID, req)
	}
	return models.CommandDetail{}, nil
}
func (s *stub) GetCommand(_ context.Context, sandboxID, cmdID string) (models.CommandDetail, error) {
	if s.getCommand != nil {
		return s.getCommand(sandboxID, cmdID)
	}
	return models.CommandDetail{}, nil
}
func (s *stub) ListCommands(_ context.Context, sandboxID string) ([]models.CommandDetail, error) {
	if s.listCommands != nil {
		return s.listCommands(sandboxID)
	}
	return []models.CommandDetail{}, nil
}
func (s *stub) KillCommand(_ context.Context, sandboxID, cmdID string, signal int) (models.CommandDetail, error) {
	if s.killCommand != nil {
		return s.killCommand(sandboxID, cmdID, signal)
	}
	return models.CommandDetail{}, nil
}
func (s *stub) StreamCommandLogs(_ context.Context, sandboxID, cmdID string) (io.ReadCloser, io.ReadCloser, error) {
	if s.streamCommandLogs != nil {
		return s.streamCommandLogs(sandboxID, cmdID)
	}
	return io.NopCloser(bytes.NewReader(nil)), io.NopCloser(bytes.NewReader(nil)), nil
}
func (s *stub) GetCommandLogs(_ context.Context, sandboxID, cmdID string) (models.CommandLogsResponse, error) {
	if s.getCommandLogs != nil {
		return s.getCommandLogs(sandboxID, cmdID)
	}
	return models.CommandLogsResponse{}, nil
}
func (s *stub) WaitCommand(_ context.Context, sandboxID, cmdID string) (models.CommandDetail, error) {
	if s.waitCommand != nil {
		return s.waitCommand(sandboxID, cmdID)
	}
	return models.CommandDetail{}, nil
}
func (s *stub) Stats(_ context.Context, id string) (models.SandboxStats, error) {
	if s.stats != nil {
		return s.stats(id)
	}
	return models.SandboxStats{}, nil
}
func (s *stub) ReadFile(_ context.Context, id, path string) (string, error) {
	return s.readFile(id, path)
}
func (s *stub) WriteFile(_ context.Context, id, path, content string) error {
	return s.writeFile(id, path, content)
}
func (s *stub) DeleteFile(_ context.Context, id, path string) error { return s.deleteFile(id, path) }
func (s *stub) ListDir(_ context.Context, id, path string) (string, error) {
	return s.listDir(id, path)
}
func (s *stub) PullImage(_ context.Context, image string) error {
	if s.pullImage != nil {
		return s.pullImage(image)
	}
	return nil
}
func (s *stub) RemoveImage(_ context.Context, id string, force bool) error {
	if s.removeImage != nil {
		return s.removeImage(id, force)
	}
	return nil
}
func (s *stub) InspectImage(_ context.Context, id string) (models.ImageDetail, error) {
	if s.inspectImage != nil {
		return s.inspectImage(id)
	}
	return models.ImageDetail{}, nil
}
func (s *stub) ListImages(_ context.Context) ([]models.ImageSummary, error) {
	if s.listImages != nil {
		return s.listImages()
	}
	return []models.ImageSummary{}, nil
}

// domainStub keeps REST contract fixtures at the DTO edge while the handler
// itself consumes only the runtime-neutral application port.
type domainStub struct {
	dto  *stub
	wait func(context.Context, sandbox.SandboxID, sandbox.CommandID) (sandbox.Command, error)
}

func parseDomainPorts(raw []string) []sandbox.Port {
	ports, err := sandbox.ParsePorts(raw)
	if err != nil {
		panic(err)
	}
	return ports
}
func (s *domainStub) Ping(ctx context.Context) error { return s.dto.Ping(ctx) }
func (s *domainStub) Create(ctx context.Context, opts sandbox.CreateOptions) (sandbox.Created, error) {
	request := models.CreateSandboxRequest{Name: opts.Name, Tags: opts.Tags, SandboxOptions: models.SandboxOptions{
		Image: opts.Image, Ports: sandbox.PortStrings(opts.Ports), Timeout: int(opts.Timeout / time.Second), Env: opts.Env,
	}}
	if opts.Resources != (sandbox.ResourceLimits{}) {
		request.Resources = &models.ResourceLimits{Memory: opts.Resources.MemoryMB, CPUs: opts.Resources.CPUs}
	}
	x, err := s.dto.Create(ctx, request)
	return sandbox.Created{Action: x.Action, ID: sandbox.SandboxID(x.ID), Name: x.Name, Image: x.Image, State: x.State, Tags: x.Tags, Ports: parseDomainPorts(x.Ports), URL: x.URL}, err
}
func (s *domainStub) List(ctx context.Context) ([]sandbox.Summary, error) {
	items, err := s.dto.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.Summary, 0, len(items))
	for _, x := range items {
		out = append(out, sandbox.Summary{ID: sandbox.SandboxID(x.ID), Name: x.Name, Image: sandbox.ImageID(x.Image), Status: x.Status, State: x.State, Ports: parseDomainPorts(x.Ports), ExpiresAt: x.ExpiresAt, URL: x.URL, Tags: x.Tags})
	}
	return out, nil
}
func (s *domainStub) Inspect(ctx context.Context, id sandbox.SandboxID) (sandbox.Detail, error) {
	x, err := s.dto.Inspect(ctx, string(id))
	return sandbox.Detail{Summary: sandbox.Summary{ID: sandbox.SandboxID(x.ID), Name: x.Name, Image: sandbox.ImageID(x.Image), Status: x.Status, State: x.Status, Ports: parseDomainPorts(x.Ports), ExpiresAt: x.ExpiresAt, URL: x.URL, Tags: x.Tags}, Running: x.Running, Resources: sandbox.ResourceLimits{MemoryMB: x.Resources.Memory, CPUs: x.Resources.CPUs}, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (s *domainStub) Start(ctx context.Context, id sandbox.SandboxID) (sandbox.Started, error) {
	x, err := s.dto.Start(ctx, string(id))
	return sandbox.Started{Status: x.Status, Ports: parseDomainPorts(x.Ports), ExpiresAt: x.ExpiresAt}, err
}
func (s *domainStub) Stop(ctx context.Context, id sandbox.SandboxID) error {
	return s.dto.Stop(ctx, string(id))
}
func (s *domainStub) Restart(ctx context.Context, id sandbox.SandboxID) (sandbox.Started, error) {
	x, err := s.dto.Restart(ctx, string(id))
	return sandbox.Started{Status: x.Status, Ports: parseDomainPorts(x.Ports), ExpiresAt: x.ExpiresAt}, err
}
func (s *domainStub) GetNetwork(ctx context.Context, id sandbox.SandboxID) (sandbox.Network, error) {
	x, err := s.dto.GetNetwork(ctx, string(id))
	if err != nil {
		return sandbox.Network{}, err
	}
	main, err := sandbox.ParsePort(x.MainPort)
	if err != nil {
		return sandbox.Network{}, err
	}
	out := sandbox.Network{Main: main}
	for guest, host := range x.PortsMap {
		p, e := sandbox.ParsePort(guest)
		if e != nil {
			return sandbox.Network{}, e
		}
		var n uint16
		if _, e = fmt.Sscanf(host, "%d", &n); e != nil {
			return sandbox.Network{}, e
		}
		out.Ports = append(out.Ports, sandbox.PublishedPort{Guest: p, Host: n})
	}
	return out, nil
}
func (s *domainStub) Remove(ctx context.Context, id sandbox.SandboxID) error {
	return s.dto.Remove(ctx, string(id))
}
func (s *domainStub) Pause(ctx context.Context, id sandbox.SandboxID) error {
	return s.dto.Pause(ctx, string(id))
}
func (s *domainStub) Resume(ctx context.Context, id sandbox.SandboxID) error {
	return s.dto.Resume(ctx, string(id))
}
func (s *domainStub) RenewExpiration(ctx context.Context, id sandbox.SandboxID, d time.Duration) error {
	return s.dto.RenewExpiration(ctx, string(id), int(d/time.Second))
}
func (s *domainStub) Stats(ctx context.Context, id sandbox.SandboxID) (sandbox.Stats, error) {
	x, err := s.dto.Stats(ctx, string(id))
	return sandbox.Stats{CPU: x.CPU, Memory: sandbox.MemoryUsage{Usage: x.Memory.Usage, Limit: x.Memory.Limit, Percent: x.Memory.Percent}, PIDs: x.PIDs}, err
}
func (s *domainStub) ExecCommand(ctx context.Context, id sandbox.SandboxID, r sandbox.ProcessRequest) (sandbox.Command, error) {
	x, err := s.dto.ExecCommand(ctx, string(id), models.ExecCommandRequest{Command: r.Command, Args: r.Args, Cwd: r.Cwd, Env: r.Env})
	return sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (s *domainStub) GetCommand(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID) (sandbox.Command, error) {
	x, err := s.dto.GetCommand(ctx, string(id), string(cmd))
	return sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (s *domainStub) ListCommands(ctx context.Context, id sandbox.SandboxID, _ *sandbox.CommandPage) ([]sandbox.Command, *sandbox.CommandCursor, error) {
	xs, err := s.dto.ListCommands(ctx, string(id))
	if err != nil {
		return nil, nil, err
	}
	out := make([]sandbox.Command, 0, len(xs))
	for _, x := range xs {
		out = append(out, sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt})
	}
	return out, nil, nil
}
func (s *domainStub) KillCommand(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID, signal int) (sandbox.Command, error) {
	x, err := s.dto.KillCommand(ctx, string(id), string(cmd), signal)
	return sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (s *domainStub) WaitCommand(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID) (sandbox.Command, error) {
	if s.wait != nil {
		return s.wait(ctx, id, cmd)
	}
	x, err := s.dto.WaitCommand(ctx, string(id), string(cmd))
	return sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
}
func (s *domainStub) StreamCommandLogs(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID) (io.ReadCloser, io.ReadCloser, error) {
	return s.dto.StreamCommandLogs(ctx, string(id), string(cmd))
}
func (s *domainStub) GetCommandLogs(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID) (sandbox.Logs, error) {
	x, err := s.dto.GetCommandLogs(ctx, string(id), string(cmd))
	return sandbox.Logs{Stdout: x.Stdout, Stderr: x.Stderr, ExitCode: x.ExitCode}, err
}
func (s *domainStub) ReadFile(ctx context.Context, id sandbox.SandboxID, path string) (string, error) {
	return s.dto.ReadFile(ctx, string(id), path)
}
func (s *domainStub) WriteFile(ctx context.Context, id sandbox.SandboxID, path, content string) error {
	return s.dto.WriteFile(ctx, string(id), path, content)
}
func (s *domainStub) DeleteFile(ctx context.Context, id sandbox.SandboxID, path string) error {
	return s.dto.DeleteFile(ctx, string(id), path)
}
func (s *domainStub) ListDir(ctx context.Context, id sandbox.SandboxID, path string) (string, error) {
	return s.dto.ListDir(ctx, string(id), path)
}
func (s *domainStub) PullImage(ctx context.Context, ref string) error {
	return s.dto.PullImage(ctx, ref)
}
func (s *domainStub) RemoveImage(ctx context.Context, ref string, force bool) error {
	return s.dto.RemoveImage(ctx, ref, force)
}
func (s *domainStub) InspectImage(ctx context.Context, ref string) (sandbox.ImageDetail, error) {
	x, err := s.dto.InspectImage(ctx, ref)
	return sandbox.ImageDetail{ImageSummary: sandbox.ImageSummary{ID: sandbox.ImageID(x.ID), Tags: x.Tags, Size: x.Size}, Created: x.Created, Architecture: x.Architecture, OS: x.OS}, err
}
func (s *domainStub) ListImages(ctx context.Context) ([]sandbox.ImageSummary, error) {
	xs, err := s.dto.ListImages(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.ImageSummary, 0, len(xs))
	for _, x := range xs {
		out = append(out, sandbox.ImageSummary{ID: sandbox.ImageID(x.ID), Tags: x.Tags, Size: x.Size})
	}
	return out, nil
}

var _ sandbox.Application = (*domainStub)(nil)

// newRouter builds a Gin engine with all sandbox routes registered for the given client.
func newRouter(fixture any) *gin.Engine {
	r := gin.New()
	var app sandbox.Application
	switch value := fixture.(type) {
	case *stub:
		app = &domainStub{dto: value}
	case *cancelableWaitStub:
		app = &domainStub{dto: value.stub, wait: func(ctx context.Context, id sandbox.SandboxID, cmd sandbox.CommandID) (sandbox.Command, error) {
			x, err := value.WaitCommand(ctx, string(id), string(cmd))
			return sandbox.Command{ID: sandbox.CommandID(x.ID), SandboxID: sandbox.SandboxID(x.SandboxID), Name: x.Name, Args: x.Args, Cwd: x.Cwd, ExitCode: x.ExitCode, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt}, err
		}}
	default:
		panic("unsupported API test fixture")
	}
	h := api.New(app)
	h.RegisterHealthCheck(r)
	h.RegisterRoutes(r.Group("/v1"))
	return r
}

// newAuthRouter builds a Gin engine with API key auth enabled on /v1.
func newAuthRouter(d *stub, key string) *gin.Engine {
	r := gin.New()
	h := api.New(&domainStub{dto: d})
	h.RegisterHealthCheck(r)
	v1 := r.Group("/v1")
	v1.Use(api.APIKeyAuth(key))
	h.RegisterRoutes(v1)
	return r
}

// do fires an HTTP request against the router and returns the recorded response.
// body is JSON-encoded when non-nil.
func do(r *gin.Engine, method, url string, body any) *httptest.ResponseRecorder {
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	req, _ := http.NewRequest(method, url, &b)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// doWithAuth fires an HTTP request with a Bearer token.
func doWithAuth(r *gin.Engine, method, url string, body any, token string) *httptest.ResponseRecorder {
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	req, _ := http.NewRequest(method, url, &b)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// ── Tests ───────────────────────────────────────────────────────────────────
