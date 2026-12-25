package docker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"opensbx/internal/images"

	"github.com/moby/moby/api/types/container"
)

func (f *dockerAPIFixture) inspectWithHostConfig(w http.ResponseWriter, host string) {
	f.mu.Lock()
	labels, _ := json.Marshal(f.containerLabels)
	f.mu.Unlock()
	_, _ = fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":%s},"State":{"Running":true},"HostConfig":%s,"NetworkSettings":{"Ports":{}}}`, f.containerID, labels, host)
}

func (f *dockerAPIFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1.53")
	key := r.Method + " " + path
	stopRequest := r.Method == http.MethodPost && path == "/containers/container-1/stop"
	defer func() {
		if stopRequest {
			select {
			case f.stopDone <- struct{}{}:
			default:
			}
		}
	}()
	f.mu.Lock()
	f.requests = append(f.requests, key)
	status := f.fail[key]
	handler := f.handlers[key]
	if sequence := f.responses[key]; len(sequence) > 0 {
		status = sequence[0]
		f.responses[key] = sequence[1:]
	}
	f.mu.Unlock()
	if status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"fixture error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if handler != nil {
		handler(w, r)
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case r.Method == http.MethodGet && path == "/info":
		runtimes := `{"runc":{}}`
		if f.runscRegistered {
			runtimes = `{"runc":{},"runsc":{}}`
		}
		storage := ""
		if f.xfsQuota {
			storage = `"Driver":"overlay2","DriverStatus":[["Backing Filesystem","xfs"]],`
		}
		_, _ = fmt.Fprintf(w, `{%s"OSType":"linux","Architecture":"aarch64","ServerVersion":"27.1.2","DefaultRuntime":%q,"Runtimes":%s}`, storage, f.defaultRuntime, runtimes)
	case r.Method == http.MethodGet && path == "/images/json":
		_, _ = w.Write([]byte(`[{"Id":"sha256:image-1","RepoTags":["alpine:latest"],"Size":123}]`))
	case r.Method == http.MethodGet && (path == "/images/alpine/json" || path == "/images/alpine:latest/json"):
		_, _ = w.Write([]byte(`{"Id":"sha256:image-1","RepoTags":["alpine:latest"],"Size":123,"Created":"2026-01-01T00:00:00Z","Architecture":"amd64","Os":"linux"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		f.mu.Lock()
		loaded, tag, digest, nativeID := f.cacheLoaded, f.cacheTag, f.cacheDigest, f.cacheNativeID
		f.mu.Unlock()
		if decoded, err := url.PathUnescape(id); err == nil {
			id = decoded
		}
		if (id != tag && id != digest && id != nativeID) || !loaded {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			break
		}
		if f.cacheInspectID != "" {
			nativeID = f.cacheInspectID
		}
		_, _ = fmt.Fprintf(w, `{"Id":%q,"RepoTags":[%q],"Architecture":"amd64","Os":"linux"}`, nativeID, tag)
	case r.Method == http.MethodPost && path == "/images/load":
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.cacheLoaded, f.loadedArchive = true, body
		loadBody := f.cacheLoadBody
		f.mu.Unlock()
		if loadBody != "" {
			_, _ = io.WriteString(w, loadBody)
			break
		}
		_, _ = w.Write([]byte("{\"stream\":\"Loaded image\"}\n"))
	case r.Method == http.MethodGet && path == "/images/get":
		f.mu.Lock()
		loaded, archive, mode, entered, release := f.cacheLoaded, f.cacheSavedArchive, f.cacheSaveMode, f.cacheSaveEntered, f.cacheSaveRelease
		if len(archive) == 0 {
			archive = f.loadedArchive
		}
		f.mu.Unlock()
		if !loaded {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			break
		}
		w.Header().Set("Content-Type", "application/x-tar")
		switch mode {
		case "status-error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"fixture image-save error"}`))
		case "truncated-reader":
			writeTruncatedImageSave(f.t, w, archive, int64(len(archive)+128))
		case "oversized-advertised":
			writeTruncatedImageSave(f.t, w, nil, images.MaxArchiveBytes+1)
		case "block-reader":
			writeBlockedImageSave(f.t, w, archive, entered, release)
		default:
			_, _ = w.Write(archive)
		}
	case r.Method == http.MethodPost && path == "/containers/create":
		var payload struct {
			container.Config
			HostConfig container.HostConfig `json:"HostConfig"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.mu.Lock()
		f.createBody, f.createHost = payload.Config, payload.HostConfig
		f.containerLabels = payload.Config.Labels
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		if f.createWarning {
			_, _ = fmt.Fprintf(w, `{"Id":%q,"Warnings":["unsupported option"]}`, f.containerID)
			break
		}
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Warnings":[]}`, f.containerID)
	case r.Method == http.MethodGet && path == "/containers/json":
		f.mu.Lock()
		labels, _ := json.Marshal(f.containerLabels)
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `[{"Id":"container-1","Names":["/demo"],"Image":"alpine:latest","Labels":%s,"State":"running","Status":"Up","Ports":[{"PrivatePort":3000,"PublicPort":32768,"Type":"tcp"}]}]`, labels)
	case r.Method == http.MethodGet && path == "/containers/container-1/json":
		f.mu.Lock()
		running, paused, labels, hostPort, env := f.running, f.paused, f.containerLabels, f.containerHostPort, append([]string(nil), f.containerEnv...)
		runtime := f.createHost.Runtime
		memory, nanoCPUs := f.createHost.Memory, f.createHost.NanoCPUs
		if f.createBody.Image == "" {
			memory, nanoCPUs = 1024<<20, 1e9
		}
		if len(f.inspectRuntimes) > 0 {
			runtime, f.inspectRuntimes = f.inspectRuntimes[0], f.inspectRuntimes[1:]
		}
		f.mu.Unlock()
		if hostPort == "" {
			hostPort = "32768"
		}
		labelsJSON, _ := json.Marshal(labels)
		envJSON, _ := json.Marshal(env)
		status := "exited"
		if running {
			status = "running"
		}
		_, _ = fmt.Fprintf(w, `{"Id":"container-1","Name":"/demo","Config":{"Image":"alpine:latest","Labels":%s,"Env":%s},"State":{"Status":%q,"Running":%t,"Paused":%t,"StartedAt":"2026-01-01T00:00:00Z","FinishedAt":"0001-01-01T00:00:00Z"},"HostConfig":{"Runtime":%q,"Memory":%d,"NanoCpus":%d},"NetworkSettings":{"Ports":{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":%q}]}}}`, labelsJSON, envJSON, status, running, paused, runtime, memory, nanoCPUs, hostPort)
	case r.Method == http.MethodGet && path == "/containers/container-2/json":
		_, _ = w.Write([]byte(`{"Id":"container-2","Name":"/demo-two","Config":{"Image":"alpine:latest","Labels":{"io.opensbx.attempt":"attempt-container-2"}},"State":{"Status":"running","Running":true,"Paused":false,"StartedAt":"2026-01-01T00:00:00Z","FinishedAt":"0001-01-01T00:00:00Z"},"HostConfig":{"Memory":1073741824,"NanoCpus":1000000000},"NetworkSettings":{"Ports":{}}}`))
	case r.Method == http.MethodHead && path == "/containers/container-1/archive":
		stat, _ := json.Marshal(container.PathStat{Name: r.URL.Query().Get("path"), Mode: os.ModeDir | 0755})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
	case r.Method == http.MethodGet && path == "/containers/container-1/archive":
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	case r.Method == http.MethodGet && path == "/containers/container-1/stats":
		body := f.statsBody
		if body == "" {
			body = `{"cpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":1000,"online_cpus":2},"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":500},"memory_stats":{"usage":50,"limit":100},"pids_stats":{"current":7}}`
		}
		_, _ = w.Write([]byte(body))
	case r.Method == http.MethodPost && path == "/containers/container-1/exec":
		body, _ := io.ReadAll(r.Body)
		var options struct {
			AttachStdin bool     `json:"AttachStdin"`
			Cmd         []string `json:"Cmd"`
			Env         []string `json:"Env"`
			WorkingDir  string   `json:"WorkingDir"`
		}
		_ = json.Unmarshal(body, &options)
		kind := classifyDockerFixtureExec(options.Cmd)
		if kind == "payload" || kind == "direct" {
			f.mu.Lock()
			var entered, release chan struct{}
			if !f.execCreateBarrierUsed {
				f.execCreateBarrierUsed = true
				entered, release = f.execCreateEntered, f.releaseExecCreate
			}
			f.mu.Unlock()
			if entered != nil {
				close(entered)
				<-release
			}
		}
		if kind == "probe" {
			f.mu.Lock()
			probeCreateStatus, probeCreateError := f.probeCreateStatus, f.probeCreateError
			if probeCreateStatus != 0 {
				f.execOptions = append(f.execOptions, string(body))
				f.execCreates = append(f.execCreates, dockerExecCreate{Kind: kind, Cmd: append([]string(nil), options.Cmd...), Env: append([]string(nil), options.Env...), WorkingDir: options.WorkingDir})
			}
			f.mu.Unlock()
			if probeCreateStatus != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(probeCreateStatus)
				message := probeCreateError
				if message == "" {
					message = "fixture probe create failure"
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
				return
			}
		}
		execID := "exec-1"
		f.mu.Lock()
		f.execStdin = options.AttachStdin
		f.execOptions = append(f.execOptions, string(body))
		f.execCount++
		switch kind {
		case "probe":
			execID = "exec-probe"
		case "payload":
			if f.execStartup != nil {
				execID = "exec-payload"
			}
		case "signal":
			execID = "exec-signal"
			if f.execStartup != nil {
				f.execStartup.signalExecCreates++
				if !f.execStartup.payloadRunning {
					f.execStartup.prematureSignals++
				}
			}
		}
		nonce := ""
		if (kind == "probe" || kind == "payload") && len(options.Cmd) > 4 {
			nonce = options.Cmd[4]
		}
		f.execCreates = append(f.execCreates, dockerExecCreate{ID: execID, Kind: kind, Cmd: append([]string(nil), options.Cmd...), Env: append([]string(nil), options.Env...), WorkingDir: options.WorkingDir})
		f.execRecords[execID] = dockerExecRecord{Kind: kind, Nonce: nonce, Cmd: append([]string(nil), options.Cmd...)}
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"Id":%q}`, execID)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/start"):
		execID := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/start")
		f.serveExecStart(w, r, execID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/json"):
		execID := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/json")
		f.serveExecInspect(w, execID)
	case r.Method == http.MethodPost && path == "/images/create":
		body := f.pullBody
		if body == "" {
			body = "{\"status\":\"done\"}\n"
		}
		_, _ = w.Write([]byte(body))
	case r.Method == http.MethodPost && path == "/containers/container-1/start":
		f.mu.Lock()
		f.running = true
		failure := f.failAfterMutation[key]
		f.mu.Unlock()
		if failure != 0 {
			writeDockerFixtureFailure(w, failure)
			break
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/container-1/stop" && f.blockStopRequests:
		f.mu.Lock()
		entered := f.stopEntered
		f.mu.Unlock()
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		<-r.Context().Done()
	case r.Method == http.MethodPost && path == "/containers/container-2/stop":
		if f.blockStopRequests {
			f.mu.Lock()
			entered := f.stopEntered
			f.mu.Unlock()
			if entered != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
			}
			<-r.Context().Done()
			break
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/container-1/restart":
		f.mu.Lock()
		f.running = true
		failure := f.failAfterMutation[key]
		f.mu.Unlock()
		if failure != 0 {
			writeDockerFixtureFailure(w, failure)
			break
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/container-1/stop":
		f.mu.Lock()
		f.running = false
		failure := f.failAfterMutation[key]
		f.mu.Unlock()
		if failure != 0 {
			writeDockerFixtureFailure(w, failure)
			break
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/container-1/pause":
		f.mu.Lock()
		f.paused = true
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/container-1/unpause":
		f.mu.Lock()
		f.paused = false
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && path == "/images/alpine:latest":
		_, _ = w.Write([]byte(`[]`))
	case r.Method == http.MethodDelete && path == "/containers/container-1":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"unknown fixture route"}`))
	}
}

func writeDockerFixtureFailure(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"message":"fixture post-mutation error"}`))
}
