//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"
	"opensbx/internal/applecontainer"
	"opensbx/internal/images"
	"opensbx/models"
)

const importedImage = "e2e-imported:local"

func TestEndToEnd(t *testing.T) {
	h := newHarness(t)
	for _, scenario := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"AuthenticationAndOrigins", h.authentication},
		{"ImagesPullExportImport", h.images},
		{"Prewarming", h.prewarming},
		{"PersistentVolumes", h.volumes},
		{"SnapshotAndClone", h.snapshots},
		{"AutomaticSnapshots", h.automaticSnapshots},
		{"IsolationPolicy", h.isolationPolicy},
		{"NamedSandboxLifecycle", h.namedLifecycle},
		{"Workspace", h.workspace},
		{"CLITransportWorkflow", h.cliWorkflow},
		{"DeveloperWorkflow", h.developerWorkflow},
		{"SandboxCommandsFilesDomainAndLifecycle", h.sandboxWorkflow},
		{"ExpirationRenewal", h.expiration},
		{"ConcurrentSandboxOperations", h.concurrentOperations},
		{"MCPOverHTTP", h.mcpWorkflow},
		{"AbruptProcessRecovery", h.abruptRecovery},
		{"AbruptExpirationRecovery", h.abruptExpirationRecovery},
		{"ShutdownAndPersistence", h.persistence},
	} {
		if !t.Run(scenario.name, scenario.run) {
			return // Dependent scenarios must not obscure the first failure.
		}
	}
	require.NoError(t, h.emptyDB(), "normal API cleanup must remove all sandbox and command records")
}

func (h *harness) authentication(t *testing.T) {
	for _, key := range []string{"", "wrong-key"} {
		status, _, err := h.request("GET", "/v1/sandboxes", nil, key, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusUnauthorized, status)
		status, _, err = h.request("POST", "/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}, key, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusUnauthorized, status)
	}
	h.api(t, "GET", "/v1/sandboxes", nil, 200, nil)
	status, _, err := h.request("GET", "/v1/sandboxes", nil, h.key, map[string]string{"Origin": "http://foreign.example"})
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, status)
}

func (h *harness) images(t *testing.T) {
	h.api(t, "POST", "/v1/sandboxes", map[string]any{"image": "e2e-missing:local"}, 400, nil)
	source, lookup := h.imageSource(t)
	invalid := json.RawMessage(fmt.Sprintf(`{"image":%q}{}`, source))
	h.api(t, "POST", "/v1/images/pull", invalid, 400, nil)
	h.api(t, "GET", "/v1/images/"+lookup, nil, 404, nil)
	h.api(t, "POST", "/v1/images/pull", map[string]any{"image": source}, 200, nil)
	var image models.ImageDetail
	h.api(t, "GET", "/v1/images/"+lookup, nil, 200, &image)
	require.Equal(t, "linux", image.OS)
	require.Positive(t, image.Size)
	require.NotEmpty(t, image.ID)
	listed := h.api(t, "GET", "/v1/images", nil, 200, nil)
	require.Contains(t, string(listed), image.ID)

	// Determine the exact private cache handle before any native materialization,
	// including creates that could fail before committing ownership metadata.
	store, err := images.Open(h.data)
	require.NoError(t, err)
	platform, err := v1.ParsePlatform(h.platform)
	require.NoError(t, err)
	resolveCtx, cancelResolve := context.WithTimeout(context.Background(), 30*time.Second)
	artifact, err := store.Resolve(resolveCtx, source, *platform)
	cancelResolve()
	require.NoError(t, err)
	require.Equal(t, image.ID, artifact.Root.Digest.String())
	h.cache = "localhost/opensbx-cache:" + strings.TrimPrefix(artifact.Manifest.Digest.String(), "sha256:")
	if h.runtime == "container" {
		h.cache, err = applecontainer.CacheReference(artifact.Manifest.Digest.String())
		require.NoError(t, err)
	} else if h.runtime == "docker" && !h.baseline[h.cache] {
		// Untagging our new cache could also delete a pre-existing dangling config.
		// Refuse that ambiguous ownership case before native materialization.
		config, err := artifact.Image.ConfigName()
		require.NoError(t, err)
		b, inspectErr := h.native("image", "inspect", config.String())
		require.Error(t, inspectErr, "workload config already exists without its managed cache tag; use an isolated Docker daemon to guarantee cleanup preserves existing images")
		require.Contains(t, string(b), "No such image", "must establish absence, not treat a runtime failure as absence")
	}
	archive := filepath.Join(h.root, "workload.tar")
	h.cli(t, "export", "--output", archive, source)
	h.cli(t, "remove", source)
	h.api(t, "GET", "/v1/images/"+lookup, nil, 404, nil)
	h.cli(t, "import", "--reference", importedImage, archive)
	h.cli(t, "inspect", importedImage)
	h.api(t, "GET", "/v1/images/"+importedImage, nil, 200, &image)
	require.Equal(t, "linux", image.OS)
	require.Equal(t, platform.Architecture, image.Architecture)
	importedResolveCtx, cancelImportedResolve := context.WithTimeout(context.Background(), 30*time.Second)
	imported, err := store.Resolve(importedResolveCtx, importedImage, *platform)
	cancelImportedResolve()
	require.NoError(t, err)
	require.Equal(t, artifact.Manifest.Digest, imported.Manifest.Digest, "archive round trip must retain the executable artifact")
}

func (h *harness) cliWorkflow(t *testing.T) {
	unauthenticated := exec.Command(h.bin, "--addr", strings.TrimPrefix(h.endpoint, "http://"), "ls")
	unauthenticated.Dir = h.root
	unauthenticated.Env = cleanEnv()
	unauthenticatedOutput, unauthenticatedErr := unauthenticated.CombinedOutput()
	require.Error(t, unauthenticatedErr, "management CLI must not bypass API authentication")
	require.Contains(t, string(unauthenticatedOutput), "HTTP 401")

	created, stderr, err := h.commandCLI(t, nil, "create", importedImage, "--name", "cli-app", "--tag", "owner=cli", "--ttl", "300s", "--quiet")
	require.NoError(t, err, "CLI create stderr=%s", stderr)
	id := strings.TrimSpace(string(created))
	require.NotEmpty(t, id)
	h.cliSandboxID = id
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, id)

	var detail models.SandboxDetail
	h.api(t, "GET", "/v1/sandboxes/"+id, nil, 200, &detail)
	require.Equal(t, id, detail.ID, "API must inspect the resource created by CLI")
	require.Equal(t, "cli-app", detail.Name)
	require.Equal(t, "cli", detail.Tags["owner"])
	listed, stderr, err := h.commandCLI(t, nil, "ls", "--json")
	require.NoError(t, err, "CLI list stderr=%s", stderr)
	require.Contains(t, string(listed), id)

	// Exact empty and large Unicode text cross the CLI HTTP transport and remain
	// observable through the independent REST interface without newline changes.
	for name, content := range map[string][]byte{
		"empty.txt": nil,
		"large.txt": []byte(strings.Repeat("a", 70*1024) + "終€"),
	} {
		path := "/tmp/cli-" + name
		stdout, stderr, err := h.commandCLI(t, content, "file", "write", id, path)
		require.NoError(t, err, "CLI file write %s stdout=%s stderr=%s", name, stdout, stderr)
		var read models.FileReadResponse
		h.api(t, "GET", "/v1/sandboxes/"+id+"/files?path="+url.QueryEscape(path), nil, 200, &read)
		require.Equal(t, string(content), read.Content)
		stdout, stderr, err = h.commandCLI(t, nil, "file", "read", id, path)
		require.NoError(t, err, "CLI file read %s stderr=%s", name, stderr)
		require.Equal(t, string(content), string(stdout), "CLI read must not add a newline")
	}

	// Foreground JSON is exactly one final object even when the guest exits nonzero.
	stdout, stderr, err := h.commandCLI(t, nil, "exec", id, "--json", "--", "sh", "-c", "printf out; printf err >&2; exit 7")
	var guestExit *exec.ExitError
	require.ErrorAs(t, err, &guestExit, "foreground exec must propagate guest status; stdout=%s stderr=%s", stdout, stderr)
	require.Equal(t, 7, guestExit.ExitCode(), "foreground exec exit mismatch stdout=%s stderr=%s", stdout, stderr)
	var result struct {
		Command models.CommandDetail `json:"command"`
		Stdout  string               `json:"stdout"`
		Stderr  string               `json:"stderr"`
	}
	require.NoError(t, json.Unmarshal(stdout, &result), "JSON stdout must contain one complete result: %s", stdout)
	require.Equal(t, "out", result.Stdout)
	require.Equal(t, "err", result.Stderr)
	require.NotEmpty(t, result.Command.ID)
	require.NotNil(t, result.Command.ExitCode)
	require.Equal(t, 7, *result.Command.ExitCode)

	// Follow a command whose log stream is initially silent for longer than the
	// stream-header budget, then emits unterminated chunks while still running.
	streamCommand, stderr, err := h.commandCLI(t, nil, "exec", id, "--detach", "--quiet", "--", "sh", "-c", "sleep 13; printf partial; sleep 2; printf '終€'")
	require.NoError(t, err, "silent detached exec stderr=%s", stderr)
	streamID := strings.TrimSpace(string(streamCommand))
	require.NotEmpty(t, streamID)
	streamCtx, streamCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer streamCancel()
	streamArgs := []string{"--addr", strings.TrimPrefix(h.endpoint, "http://"), "logs", id, streamID, "--follow"}
	streamCLI := exec.CommandContext(streamCtx, h.bin, streamArgs...)
	streamCLI.Dir = h.root
	streamCLI.Env = append(cleanEnv(), "API_KEY="+h.key)
	chunks := make(chan []byte, 16)
	var streamStderr lockedLog
	streamCLI.Stdout, streamCLI.Stderr = processChunkCapture{chunks: chunks}, &streamStderr
	require.NoError(t, streamCLI.Start())
	streamDone := make(chan error, 1)
	go func() { streamDone <- streamCLI.Wait() }()
	select {
	case data := <-chunks:
		t.Fatalf("follow emitted guest data during the expected silent interval: %q", data)
	case err := <-streamDone:
		t.Fatalf("silent log observer exited before guest output: %v stderr=%q", err, streamStderr.text())
	case <-time.After(10*time.Second + 500*time.Millisecond):
	}
	var stillRunning models.CommandResponse
	h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+streamID, nil, 200, &stillRunning)
	require.Nil(t, stillRunning.Command.ExitCode, "long-silent guest must remain active after stream headers were received")
	var streamed strings.Builder
	select {
	case data := <-chunks:
		streamed.Write(data)
	case err := <-streamDone:
		require.NoError(t, err, "follow exited before first partial chunk; stderr=%s", streamStderr.text())
	case <-time.After(5 * time.Second):
		streamCancel()
		t.Fatal("follow did not emit partial log bytes after the silent interval")
	}
	var partialStillRunning models.CommandResponse
	h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+streamID, nil, 200, &partialStillRunning)
	require.Nil(t, partialStillRunning.Command.ExitCode, "partial output must arrive before the command completes")
	streamEnded := false
	for !streamEnded {
		select {
		case data := <-chunks:
			streamed.Write(data)
		case err := <-streamDone:
			require.NoError(t, err, "follow stderr=%s", streamStderr.text())
			streamEnded = true
		case <-time.After(20 * time.Second):
			streamCancel()
			t.Fatal("follow did not complete after the guest closed its log streams")
		}
	}
	for {
		select {
		case data := <-chunks:
			streamed.Write(data)
		default:
			goto streamCollected
		}
	}
streamCollected:
	require.Equal(t, "partial終€", streamed.String(), "raw follow concatenation must preserve unterminated Unicode output")
	var streamFinished models.CommandResponse
	h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+streamID, nil, 200, &streamFinished)
	require.NotNil(t, streamFinished.Command.ExitCode)
	require.Zero(t, *streamFinished.Command.ExitCode)

	// A separate interactive command remains detachable, killable and waitable.
	commandID, stderr, err := h.commandCLI(t, nil, "exec", id, "--detach", "--quiet", "--", "sleep", "60")
	require.NoError(t, err, "detached exec stderr=%s", stderr)
	commandIDText := strings.TrimSpace(string(commandID))
	require.NotEmpty(t, commandIDText)
	_, stderr, err = h.commandCLI(t, nil, "command", "kill", id, commandIDText, "--signal", "TERM")
	require.NoError(t, err, "command kill stderr=%s", stderr)
	_, stderr, err = h.commandCLI(t, nil, "command", "wait", id, commandIDText)
	var waitExit *exec.ExitError
	require.ErrorAs(t, err, &waitExit, "wait must return the guest's nonzero status; stderr=%s", stderr)
	require.NotZero(t, waitExit.ExitCode())

	// Identical guest argv must not make a targeted kill affect its sibling.
	firstDuplicate := h.command(t, id, "sleep", "60")
	siblingDuplicate := h.command(t, id, "sleep", "60")
	_, stderr, err = h.commandCLI(t, nil, "command", "kill", id, firstDuplicate.ID, "--signal", "TERM")
	require.NoError(t, err, "supported node:25-alpine image must permit precise command signaling; stderr=%s", stderr)
	eventually(t, 5*time.Second, "the selected duplicate command must finish", func() (bool, string) {
		status := h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+firstDuplicate.ID, nil, 200, nil)
		var result models.CommandResponse
		if err := json.Unmarshal(status, &result); err != nil {
			return false, err.Error()
		}
		return result.Command.ExitCode != nil, fmt.Sprintf("selected command=%+v", result.Command)
	})
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		status := h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+siblingDuplicate.ID, nil, 200, nil)
		var sibling models.CommandResponse
		require.NoError(t, json.Unmarshal(status, &sibling))
		require.Nil(t, sibling.Command.ExitCode, "killing one command must leave identical-argv sibling running: %+v", sibling.Command)
		time.Sleep(50 * time.Millisecond)
	}
	h.api(t, "POST", "/v1/sandboxes/"+id+"/cmd/"+siblingDuplicate.ID+"/kill", map[string]int{"signal": 15}, 200, nil)
	eventually(t, 5*time.Second, "remaining duplicate command cleanup", func() (bool, string) {
		status := h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+siblingDuplicate.ID, nil, 200, nil)
		var result models.CommandResponse
		if err := json.Unmarshal(status, &result); err != nil {
			return false, err.Error()
		}
		return result.Command.ExitCode != nil, fmt.Sprintf("sibling command=%+v", result.Command)
	})

	// API management of the CLI-owned resource remains visible to CLI callers.
	h.api(t, "POST", "/v1/sandboxes/"+id+"/stop", nil, 200, nil)
	_, stderr, err = h.commandCLI(t, nil, "sandbox", "start", id)
	require.NoError(t, err, "CLI sandbox start stderr=%s", stderr)
	require.True(t, h.inspect(t, id).Running)
}

func (h *harness) create(t *testing.T, ports []string) models.CreateSandboxResponse {
	return h.createWithTimeout(t, ports, 300)
}

func (h *harness) createWithTimeout(t *testing.T, ports []string, timeout int) models.CreateSandboxResponse {
	t.Helper()
	var created models.CreateSandboxResponse
	h.api(t, "POST", "/v1/sandboxes", models.SandboxOptions{Image: importedImage, Ports: ports, Timeout: timeout}, 201, &created)
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, created.ID)
	require.NotEqual(t, created.ID, h.owned[created.ID])
	states, err := h.inventory()
	require.NoError(t, err)
	require.Equal(t, "running", states[h.owned[created.ID]], "the created sandbox must actually run in the selected runtime")
	return created
}

func (h *harness) inspect(t *testing.T, id string) models.SandboxDetail {
	t.Helper()
	var detail models.SandboxDetail
	h.api(t, "GET", "/v1/sandboxes/"+id, nil, 200, &detail)
	return detail
}

func (h *harness) command(t *testing.T, id, command string, args ...string) models.CommandDetail {
	t.Helper()
	var response models.CommandResponse
	h.api(t, "POST", "/v1/sandboxes/"+id+"/cmd", models.ExecCommandRequest{Command: command, Args: args}, 200, &response)
	require.NotEmpty(t, response.Command.ID)
	return response.Command
}

func (h *harness) waitCommand(t *testing.T, id, cmd string) models.CommandDetail {
	t.Helper()
	var response models.CommandResponse
	eventually(t, 20*time.Second, "command must terminate", func() (bool, string) {
		h.api(t, "GET", "/v1/sandboxes/"+id+"/cmd/"+cmd, nil, 200, &response)
		return response.Command.ExitCode != nil, fmt.Sprintf("command=%+v", response.Command)
	})
	return response.Command
}

func (h *harness) remove(t *testing.T, id string) {
	t.Helper()
	h.api(t, "DELETE", "/v1/sandboxes/"+id, nil, 204, nil)
	h.api(t, "GET", "/v1/sandboxes/"+id, nil, 404, nil)
	states, err := h.inventory()
	require.NoError(t, err)
	require.NotContains(t, states, h.owned[id], "API deletion must remove the real resource")
}

func (h *harness) startApp(t *testing.T, id, marker string) {
	t.Helper()
	script := fmt.Sprintf(`require('http').createServer((req,res)=>{res.setHeader('Content-Type','text/plain');res.end(%q+'|'+req.url)}).listen(3000,'0.0.0.0')`, marker)
	h.api(t, "PUT", "/v1/sandboxes/"+id+"/files?path=/tmp/app.js", models.FileWriteRequest{Content: script}, 200, nil)
	h.command(t, id, "node", "/tmp/app.js")
}

func expectApp(t *testing.T, rawURL, marker string) {
	t.Helper()
	eventually(t, 20*time.Second, "returned sandbox domain must serve its app", func() (bool, string) {
		status, body, err := appRequest(rawURL)
		return err == nil && status == 200 && body == marker, fmt.Sprintf("url=%s status=%d body=%q err=%v", rawURL, status, body, err)
	})
}

func expectUnavailable(t *testing.T, rawURL string) {
	t.Helper()
	status, body, err := appRequest(rawURL)
	require.NoError(t, err, "the proxy itself must remain reachable")
	require.GreaterOrEqual(t, status, 400, "stopped/deleted sandbox served success: %s", body)
}

func (h *harness) sandboxWorkflow(t *testing.T) {
	sb := h.create(t, []string{"3000"})
	detail := h.inspect(t, sb.ID)
	require.True(t, detail.Running)
	require.Equal(t, sb.URL, detail.URL)
	require.NotEmpty(t, sb.URL)
	u, err := url.Parse(sb.URL)
	require.NoError(t, err)
	require.Equal(t, sb.Name+".localhost", u.Hostname())
	control, err := url.Parse(h.endpoint)
	require.NoError(t, err)
	require.Equal(t, control.Port(), u.Port())
	require.Contains(t, string(h.api(t, "GET", "/v1/sandboxes", nil, 200, nil)), sb.ID)
	var network models.SandboxNetwork
	h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/network", nil, 200, &network)
	require.Equal(t, "3000/tcp", network.MainPort)
	require.NotEmpty(t, network.PortsMap[network.MainPort])
	var stats models.SandboxStats
	h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/stats", nil, 200, &stats)
	require.Positive(t, stats.Memory.Limit)
	h.checkRejectedMutations(t, sb.ID)
	if h.runtime == "docker" || h.runtime == "container" {
		h.checkCommandAdmission(t, sb.ID)
	}

	cmd := h.command(t, sb.ID, "sh", "-c", "printf 'e2e-stdout'; printf 'e2e-stderr' >&2; exit 7")
	finished := h.waitCommand(t, sb.ID, cmd.ID)
	require.Equal(t, 7, *finished.ExitCode)
	var logs models.CommandLogsResponse
	h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/cmd/"+cmd.ID+"/logs", nil, 200, &logs)
	require.Equal(t, "e2e-stdout", logs.Stdout)
	require.Equal(t, "e2e-stderr", logs.Stderr)
	stream := h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/cmd/"+cmd.ID+"/logs?stream=true", nil, 200, nil)
	require.Contains(t, string(stream), "e2e-stdout")
	require.Contains(t, string(stream), "e2e-stderr")
	long := h.command(t, sb.ID, "sleep", "300")
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/cmd/"+long.ID+"/kill", json.RawMessage(`{"signal":15}oops`), 400, nil)
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/cmd/"+long.ID+"/kill", map[string]int{"signal": 15}, 200, nil)
	require.NotZero(t, *h.waitCommand(t, sb.ID, long.ID).ExitCode)

	file := "/v1/sandboxes/" + sb.ID + "/files?path=/tmp/e2e.txt"
	h.api(t, "PUT", file, models.FileWriteRequest{Content: sb.ID}, 200, nil)
	var read models.FileReadResponse
	h.api(t, "GET", file, nil, 200, &read)
	require.Equal(t, sb.ID, read.Content)
	require.Contains(t, string(h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/files/list?path=/tmp", nil, 200, nil)), "e2e.txt")
	if h.runtime == "docker" || h.runtime == "container" {
		for _, tc := range []struct {
			method, path string
			status       int
			code         string
		}{
			{"GET", "?path=/tmp/absent", 404, "NOT_FOUND"},
			{"GET", "/list?path=/tmp/absent", 404, "NOT_FOUND"},
			{"GET", "?path=/tmp", 400, "BAD_REQUEST"},
			{"GET", "/list?path=/tmp/e2e.txt", 400, "BAD_REQUEST"},
			{"PUT", "?path=/tmp/absent/", 400, "BAD_REQUEST"},
		} {
			var body any
			if tc.method == "PUT" {
				body = models.FileWriteRequest{Content: "example"}
			}
			reply := h.api(t, tc.method, "/v1/sandboxes/"+sb.ID+"/files"+tc.path, body, tc.status, nil)
			require.Contains(t, string(reply), tc.code)
			require.NotContains(t, string(reply), h.owned[sb.ID])
		}
		h.api(t, "DELETE", "/v1/sandboxes/"+sb.ID+"/files?path=/tmp/absent", nil, 204, nil)
	}

	h.startApp(t, sb.ID, sb.ID)
	for _, path := range []string{"/", "/v1/health", "/swagger/index.html", "/v1/mcp"} {
		expectApp(t, sb.URL+path, sb.ID+"|"+path)
	}
	if h.runtime == "docker" || h.runtime == "firecracker" {
		h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, 200, nil)
		h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, 200, nil)
		expectApp(t, sb.URL+"/", sb.ID+"|/")
	} else {
		unsupported := h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, 400, nil)
		require.Contains(t, string(unsupported), "unsupported")
	}
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/stop", nil, 200, nil)
	require.False(t, h.inspect(t, sb.ID).Running)
	if h.runtime == "docker" || h.runtime == "container" {
		reply := h.api(t, "GET", file, nil, 409, nil)
		require.Contains(t, string(reply), "CONFLICT")
		require.NotContains(t, string(reply), h.owned[sb.ID])
	}
	expectUnavailable(t, sb.URL)
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/start", nil, 200, nil)
	h.api(t, "GET", file, nil, 200, &read)
	require.Equal(t, sb.ID, read.Content, "stop/start must retain files")
	h.startApp(t, sb.ID, sb.ID)
	expectApp(t, h.inspect(t, sb.ID).URL+"/", sb.ID+"|/")
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/restart", nil, 200, nil)
	h.startApp(t, sb.ID, sb.ID)
	expectApp(t, h.inspect(t, sb.ID).URL+"/", sb.ID+"|/")
	h.api(t, "DELETE", file, nil, 204, nil)
	deleted := h.command(t, sb.ID, "sh", "-c", "test ! -e /tmp/e2e.txt")
	require.Zero(t, *h.waitCommand(t, sb.ID, deleted.ID).ExitCode, "delete must remove the actual guest file")
	h.remove(t, sb.ID)
	expectUnavailable(t, sb.URL)
}

func (h *harness) checkCommandAdmission(t *testing.T, id string) {
	t.Helper()
	path := "/v1/sandboxes/" + id + "/cmd"
	bad := []models.ExecCommandRequest{{Command: "-bad"}, {Command: "true", Args: []string{strings.Repeat("x", 65536)}}}
	if h.runtime == "docker" {
		bad = []models.ExecCommandRequest{{Command: "pwd", Cwd: "relative"}, {Command: "pwd", Cwd: "/nonexistent"}, {Command: "pwd", Cwd: "/etc/os-release"}}
	}
	before := h.api(t, "GET", path, nil, 200, nil)
	for _, req := range bad {
		reply := h.api(t, "POST", path, req, 400, nil)
		require.Contains(t, string(reply), "BAD_REQUEST")
		require.NotContains(t, string(reply), "identity")
	}
	require.JSONEq(t, string(before), string(h.api(t, "GET", path, nil, 200, nil)))
	if h.runtime == "docker" {
		out, stderr, err := h.commandCLI(t, nil, "exec", id, "--cwd", "/tmp", "--", "pwd")
		require.NoError(t, err, "%s", stderr)
		require.Equal(t, "/tmp\n", string(out))
	}
	// A concurrent reader must be able to use any ID returned by the list,
	// even while the POST is still establishing the guest identity.
	type result struct {
		status int
		data   []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		status, data, err := h.request("POST", path, models.ExecCommandRequest{Command: "sleep", Args: []string{"0.35"}}, h.key, nil)
		done <- result{status, data, err}
	}()
	var observed string
	eventually(t, 10*time.Second, "command history registration", func() (bool, string) {
		var list models.CommandListResponse
		body := h.api(t, "GET", path, nil, 200, &list)
		for _, cmd := range list.Commands {
			if cmd.Name != "sleep" {
				continue
			}
			require.False(t, cmd.Unobserved)
			observed = cmd.ID
			return true, ""
		}
		return false, string(body)
	})
	var detail models.CommandResponse
	h.api(t, "GET", path+"/"+observed, nil, 200, &detail)
	require.False(t, detail.Command.Unobserved)
	h.api(t, "GET", path+"/"+observed+"/logs", nil, 200, nil)
	reply := <-done
	require.NoError(t, reply.err)
	require.Equal(t, 200, reply.status, "%s", reply.data)
	var started models.CommandResponse
	require.NoError(t, json.Unmarshal(reply.data, &started))
	require.Equal(t, observed, started.Command.ID)
	require.Equal(t, new(0), h.waitCommand(t, id, observed).ExitCode)
}

func (h *harness) checkRejectedMutations(t *testing.T, id string) {
	t.Helper()
	base := "/v1/sandboxes/" + id
	before := h.api(t, "GET", base+"/cmd", nil, 200, nil)
	h.api(t, "POST", base+"/cmd?wait=true", json.RawMessage(`{"command":"touch","args":["/tmp/rejected"]}{}`), 400, nil)
	require.JSONEq(t, string(before), string(h.api(t, "GET", base+"/cmd", nil, 200, nil)))
	listing := h.api(t, "GET", base+"/files/list?path=/tmp", nil, 200, nil)
	require.NotContains(t, string(listing), "rejected")
	deadline := h.inspect(t, id).ExpiresAt
	h.api(t, "POST", base+"/renew-expiration", json.RawMessage(`{"timeout":40}invalid`), 400, nil)
	require.Equal(t, deadline, h.inspect(t, id).ExpiresAt)

	file := base + "/files?path=/tmp/name%EF%BF%BD"
	control := models.FileWriteRequest{Content: "control�😀"}
	h.api(t, "PUT", file, control, 200, nil)
	h.api(t, "PUT", base+"/files?path=/tmp/name%FF", models.FileWriteRequest{Content: "changed"}, 400, nil)
	h.api(t, "DELETE", base+"/files?path=/tmp/name%FF", nil, 400, nil)
	for _, raw := range []string{"\xff", `\ud800`} {
		h.api(t, "PUT", file, json.RawMessage(`{"content":"`+raw+`"}`), 400, nil)
	}
	var read models.FileReadResponse
	h.api(t, "GET", file, nil, 200, &read)
	require.Equal(t, control.Content, read.Content)
}

func (h *harness) expiration(t *testing.T) {
	sb := h.create(t, nil)
	path := "/v1/sandboxes/" + sb.ID + "/renew-expiration"
	h.api(t, "POST", path, map[string]int{"timeout": 4}, 200, nil)
	old := h.inspect(t, sb.ID).ExpiresAt
	require.NotNil(t, old)
	h.api(t, "POST", path, map[string]int{"timeout": 9}, 200, nil)
	newExpiry := h.inspect(t, sb.ID).ExpiresAt
	require.NotNil(t, newExpiry)
	require.True(t, newExpiry.After(*old))
	eventually(t, 7*time.Second, "sandbox must survive the superseded deadline", func() (bool, string) {
		detail := h.inspect(t, sb.ID)
		require.True(t, detail.Running, "sandbox stopped before renewed expiration")
		return time.Now().After(old.Add(300 * time.Millisecond)), "waiting for original expiration"
	})
	eventually(t, 55*time.Second, "renewed expiration must stop the sandbox and complete its durable stop intent", func() (bool, string) {
		detail := h.inspect(t, sb.ID)
		return !detail.Running && detail.ExpiresAt == nil, fmt.Sprintf("sandbox still running=%t or deadline/pending stop remains=%v", detail.Running, detail.ExpiresAt)
	})
	states, err := h.inventory()
	require.NoError(t, err)
	require.Contains(t, []string{"stopped", "exited"}, states[h.owned[sb.ID]])
	h.remove(t, sb.ID)
}

func (h *harness) concurrentOperations(t *testing.T) {
	const count = 3
	sandboxes := make([]models.CreateSandboxResponse, count)
	for i := range sandboxes {
		sandboxes[i] = h.create(t, nil)
	}
	type outcome struct {
		id, commandID string
		code          int
		err           error
	}
	results := make(chan outcome, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, sb := range sandboxes {
		wg.Add(1)
		go func(sb models.CreateSandboxResponse) {
			defer wg.Done()
			<-start
			r := outcome{id: sb.ID}
			status, body, err := h.request("POST", "/v1/sandboxes/"+sb.ID+"/renew-expiration", map[string]int{"timeout": 300}, h.key, nil)
			if err != nil || status != http.StatusOK {
				r.err = fmt.Errorf("renew expiration: status=%d error=%v body=%s", status, err, body)
				results <- r
				return
			}
			status, body, err = h.request("POST", "/v1/sandboxes/"+sb.ID+"/cmd", models.ExecCommandRequest{Command: "echo", Args: []string{sb.ID}}, h.key, nil)
			if err != nil || status != http.StatusOK {
				r.err = fmt.Errorf("start command: status=%d error=%v body=%s", status, err, body)
				results <- r
				return
			}
			var command models.CommandResponse
			if err := json.Unmarshal(body, &command); err != nil {
				r.err = err
				results <- r
				return
			}
			r.commandID = command.Command.ID
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				status, body, err = h.request("GET", "/v1/sandboxes/"+sb.ID+"/cmd/"+r.commandID, nil, h.key, nil)
				if err != nil || status != http.StatusOK {
					r.err = fmt.Errorf("wait for command: status=%d error=%v body=%s", status, err, body)
					results <- r
					return
				}
				if err := json.Unmarshal(body, &command); err != nil {
					r.err = err
					results <- r
					return
				}
				if command.Command.ExitCode != nil {
					r.code = *command.Command.ExitCode
					results <- r
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			r.err = fmt.Errorf("command did not finish within 20 seconds")
			results <- r
		}(sb)
	}
	close(start)
	wg.Wait()
	close(results)
	observed := map[string]outcome{}
	for result := range results {
		require.NoError(t, result.err, "concurrent operations for %s", result.id)
		require.NotEmpty(t, result.commandID)
		require.Zero(t, result.code)
		observed[result.id] = result
	}
	require.Len(t, observed, count)
	for _, sb := range sandboxes {
		require.True(t, h.inspect(t, sb.ID).Running)
		h.remove(t, sb.ID)
	}
}

func (h *harness) abruptRecovery(t *testing.T) {
	var sb models.CreateSandboxResponse
	request := map[string]any{"image": importedImage, "name": "survivor", "tags": map[string]string{"test": "recovery"}}
	h.api(t, "POST", "/v1/sandboxes/ensure", request, 201, &sb)
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, sb.ID)
	file := "/v1/sandboxes/" + sb.ID + "/files?path=/tmp/crash-recovery.txt"
	h.api(t, "PUT", file, models.FileWriteRequest{Content: sb.ID}, 200, nil)
	command := h.command(t, sb.ID, "sleep", "300")
	require.NotEmpty(t, command.ID)
	disconnected, stream := h.openRun(t, 300)
	require.NoError(t, stream.Body.Close())
	require.Eventually(t, func() bool {
		states, err := h.inventory()
		_, present := states[disconnected]
		return err == nil && !present
	}, 30*time.Second, 250*time.Millisecond, "disconnect must remove an ephemeral sandbox")
	interrupted, _ := h.openRun(t, 300)
	require.NoError(t, h.crash(), "simulate an ungraceful server process failure")

	// The native backend survives an OpenSBX process crash. A fresh process must
	// rediscover and safely manage the exact rows from its durable execution DB.
	h.start(t)
	states, err := h.inventory()
	require.NoError(t, err)
	require.Equal(t, "running", states[h.owned[sb.ID]], "crash recovery must keep the existing sandbox identity manageable")
	require.NotContains(t, states, interrupted, "crash recovery must delete the interrupted run")
	var recovered models.CreateSandboxResponse
	h.api(t, "POST", "/v1/sandboxes/ensure", request, 200, &recovered)
	require.Equal(t, sb.ID, recovered.ID)
	require.Equal(t, "reused", recovered.Action)
	require.Equal(t, "recovery", recovered.Tags["test"])
	detail := h.inspect(t, sb.ID)
	require.True(t, detail.Running)
	var read models.FileReadResponse
	h.api(t, "GET", file, nil, 200, &read)
	require.Equal(t, sb.ID, read.Content)
	var history models.CommandListResponse
	h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/cmd", nil, 200, &history)
	require.Len(t, history.Commands, 1)
	require.Equal(t, command.ID, history.Commands[0].ID)
	require.Equal(t, command.Name, history.Commands[0].Name)
	require.True(t, history.Commands[0].Unobserved)
	require.Nil(t, history.Commands[0].ExitCode)
	require.Nil(t, history.Commands[0].FinishedAt)
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/stop", nil, 200, nil)
	require.False(t, h.inspect(t, sb.ID).Running)
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/renew-expiration", models.RenewExpirationRequest{Timeout: 60}, 409, nil)
	h.remove(t, sb.ID)
}

func (h *harness) abruptExpirationRecovery(t *testing.T) {
	const timeout = 15
	sb := h.createWithTimeout(t, nil, timeout)
	deadline := h.inspect(t, sb.ID).ExpiresAt
	require.NotNil(t, deadline)
	require.True(t, deadline.After(time.Now().Add(2*time.Second)), "test-owned TTL must remain in the future through setup")
	states, err := h.inventory()
	require.NoError(t, err)
	require.Equal(t, "running", states[h.owned[sb.ID]], "resource must be running before SIGKILL")
	require.NoError(t, h.crash(), "kill only the isolated OpenSBX process")
	if wait := time.Until(*deadline) + 300*time.Millisecond; wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		<-timer.C
	}

	// The fresh process has a bounded warm-up and can serve while transient native
	// stop work remains queued. Observe same-process recovery until it clears the
	// durable deadline and stops this exact owned resource.
	h.start(t)
	eventually(t, 45*time.Second, "same-process recovery must stop the overdue sandbox after startup", func() (bool, string) {
		detail := h.inspect(t, sb.ID)
		return !detail.Running && detail.ExpiresAt == nil, fmt.Sprintf("running=%t expires_at=%v", detail.Running, detail.ExpiresAt)
	})
	states, err = h.inventory()
	require.NoError(t, err)
	require.Contains(t, []string{"stopped", "exited"}, states[h.owned[sb.ID]])
	h.remove(t, sb.ID)
}

func (h *harness) persistence(t *testing.T) {
	sb := h.create(t, nil)
	file := "/v1/sandboxes/" + sb.ID + "/files?path=/tmp/persist.txt"
	h.api(t, "PUT", file, models.FileWriteRequest{Content: sb.ID}, 200, nil)
	empty := h.command(t, sb.ID, "true", []string{}...)
	require.Equal(t, []string{}, empty.Args)
	waited, stderr, err := h.commandCLI(t, nil, "command", "wait", sb.ID, empty.ID, "--json")
	require.NoError(t, err, "%s", stderr)
	var result models.CommandResponse
	require.NoError(t, json.Unmarshal(waited, &result))
	require.Equal(t, empty.ID, result.Command.ID)
	require.Equal(t, []string{}, result.Command.Args)
	checkHistory := func() {
		t.Helper()
		require.Equal(t, []string{}, h.waitCommand(t, sb.ID, empty.ID).Args)
		var history models.CommandListResponse
		h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/cmd", nil, 200, &history)
		for _, item := range history.Commands {
			if item.ID == empty.ID {
				require.Equal(t, []string{}, item.Args)
				return
			}
		}
		t.Fatal("missing completed command")
	}
	checkHistory()
	h.command(t, sb.ID, "sleep", "300")
	require.NoError(t, h.stop(), "SIGTERM must gracefully stop the real process")
	states, err := h.inventory()
	require.NoError(t, err)
	require.Contains(t, []string{"stopped", "exited"}, states[h.owned[sb.ID]], "shutdown must stop the native sandbox")
	h.start(t)
	detail := h.inspect(t, sb.ID)
	require.Equal(t, sb.ID, detail.ID)
	require.False(t, detail.Running)
	h.api(t, "POST", "/v1/sandboxes/"+sb.ID+"/start", nil, 200, nil)
	var read models.FileReadResponse
	h.api(t, "GET", file, nil, 200, &read)
	require.Equal(t, sb.ID, read.Content)
	checkHistory()
	require.Contains(t, string(h.api(t, "GET", "/v1/sandboxes/"+sb.ID+"/cmd", nil, 200, nil)), "sleep")
	h.remove(t, sb.ID)
	h.cli(t, "remove", importedImage)
	var remaining []models.ImageSummary
	require.NoError(t, json.Unmarshal(h.cli(t, "list"), &remaining))
	require.Empty(t, remaining, "managed image catalog must be empty before directory cleanup")
}
