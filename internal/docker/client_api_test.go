package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
)

func TestDockerAPIFixtureRejectsUnknownResourceIDsAndMutationPaths(t *testing.T) {
	fixture := &dockerAPIFixture{fail: map[string]int{}, containerID: "container-1", stopDone: make(chan struct{}, 1)}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1.53/containers/other/exec"},
		{http.MethodPost, "/v1.53/containers/other/start"},
		{http.MethodPost, "/v1.53/containers/other/stop"},
		{http.MethodPost, "/v1.53/containers/other/restart"},
		{http.MethodPost, "/v1.53/containers/other/pause"},
		{http.MethodPost, "/v1.53/containers/other/unpause"},
		{http.MethodPost, "/v1.53/exec/other/start"},
		{http.MethodGet, "/v1.53/exec/other/json"},
		{http.MethodDelete, "/v1.53/containers/other"},
		{http.MethodDelete, "/v1.53/images/other:latest"},
		{http.MethodPost, "/v1.53/images/other/create"},
	} {
		t.Run(tc.method+"_"+strings.TrimPrefix(tc.path, "/v1.53"), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(tc.method, tc.path, nil)
			fixture.serveHTTP(recorder, request)
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("fixture route %s %s returned %d, want 404", tc.method, tc.path, recorder.Code)
			}
		})
	}
}

func TestDockerClientCreateInspectListAndLifecycle(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	created, err := dc.Create(ctx, runtimeio.CreateSandboxRequest{
		Image: "alpine:latest", Ports: []string{"3000"}, Timeout: 600,
		Resources: &runtimeio.ResourceLimits{Memory: 512, CPUs: 1.5}, Env: []string{"MODE=test"},
	})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	if created.ID != "container-1" || created.Name == "" || len(created.Ports) != 1 || created.Ports[0] != "3000/tcp" {
		t.Fatalf("Create() response = %+v", created)
	}
	createdRow, err := dc.repo.FindByID(created.ID)
	if err != nil || createdRow == nil || createdRow.ExpiresAt == nil {
		t.Fatalf("Create() did not persist its absolute expiration: row=%+v err=%v", createdRow, err)
	}
	fixture.mu.Lock()
	if fixture.createBody.Image != "alpine:latest" || fixture.createBody.Env[0] != "MODE=test" {
		t.Errorf("container config did not retain requested image/env: %+v", fixture.createBody)
	}
	if fixture.createHost.Resources.Memory != 512*1024*1024 || fixture.createHost.Resources.NanoCPUs != 1500000000 {
		t.Errorf("resource limits not converted to Docker units: %+v", fixture.createHost.Resources)
	}
	if fixture.createHost.Init == nil || !*fixture.createHost.Init {
		t.Error("default sandbox must request signal forwarding by Docker init")
	}
	fixture.mu.Unlock()

	detail, err := dc.Inspect(ctx, created.ID)
	if err != nil || !detail.Running || detail.Name != "demo" || detail.Resources.Memory != 512 || detail.Resources.CPUs != 1.5 {
		t.Fatalf("Inspect() = %+v, %v", detail, err)
	}
	list, err := dc.List(ctx)
	if err != nil || len(list) != 1 || list[0].State != "running" || list[0].Name != "demo" {
		t.Fatalf("List() = %+v, %v", list, err)
	}
	network, err := dc.GetNetwork(ctx, created.ID)
	if err != nil || network.MainPort != "3000/tcp" || network.PortsMap["3000/tcp"] != "32768" {
		t.Fatalf("GetNetwork() = %+v, %v", network, err)
	}
	fixture.mu.Lock()
	fixture.running = false
	fixture.mu.Unlock()
	started, err := dc.Start(ctx, created.ID)
	if err != nil || started.Status != "started" || len(started.Ports) != 1 || started.ExpiresAt == nil {
		t.Fatalf("Start() = %+v, %v", started, err)
	}
	startedRow, err := dc.repo.FindByID(created.ID)
	if err != nil || startedRow == nil || startedRow.ExpiresAt == nil || !startedRow.ExpiresAt.Equal(*started.ExpiresAt) {
		t.Fatalf("Start() response/persisted deadline mismatch: response=%v row=%+v err=%v", started.ExpiresAt, startedRow, err)
	}
	if err := dc.Stop(ctx, created.ID); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	stoppedRow, err := dc.repo.FindByID(created.ID)
	if err != nil || stoppedRow == nil || stoppedRow.ExpiresAt != nil {
		t.Fatalf("Stop() did not clear durable deadline: row=%+v err=%v", stoppedRow, err)
	}
	restarted, err := dc.Restart(ctx, created.ID)
	if err != nil || restarted.Status != "restarted" || restarted.ExpiresAt == nil {
		t.Fatalf("Restart() = %+v, %v", restarted, err)
	}
	restartedRow, err := dc.repo.FindByID(created.ID)
	if err != nil || restartedRow == nil || restartedRow.ExpiresAt == nil || !restartedRow.ExpiresAt.Equal(*restarted.ExpiresAt) {
		t.Fatalf("Restart() response/persisted deadline mismatch: response=%v row=%+v err=%v", restarted.ExpiresAt, restartedRow, err)
	}
	if err := dc.Pause(ctx, created.ID); err != nil {
		t.Fatalf("Pause() error: %v", err)
	}
	if err := dc.Resume(ctx, created.ID); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if err := dc.RenewExpiration(ctx, created.ID, 120); err != nil {
		t.Fatalf("RenewExpiration() error: %v", err)
	}
	renewedRow, err := dc.repo.FindByID(created.ID)
	renewedTimer := dc.getTimerEntry(created.ID)
	if err != nil || renewedRow == nil || renewedRow.ExpiresAt == nil || renewedTimer == nil || !renewedRow.ExpiresAt.Equal(renewedTimer.expiresAt) {
		t.Fatalf("RenewExpiration() deadline not durable and synchronized: row=%+v timer=%v err=%v", renewedRow, entryDeadline(renewedTimer), err)
	}
	if err := dc.Remove(ctx, created.ID); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	if got, err := dc.repo.FindByID(created.ID); err != nil || got != nil {
		t.Fatalf("sandbox record after Remove() = %v, %v; want nil, nil", got, err)
	}
}

func TestDockerClientEmptyListAndNetworkMainPortFallback(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	items, err := dc.List(context.Background())
	if err != nil || len(items) != 0 {
		t.Fatalf("List() for empty DB = %v, %v", items, err)
	}
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo", Ports: database.JSONMap{"3000/tcp": "32768"}}); err != nil {
		t.Fatal(err)
	}
	fixture.fail["GET /containers/json"] = http.StatusInternalServerError
	if _, err := dc.List(context.Background()); err == nil {
		t.Fatal("List() should surface Docker list errors")
	}
	delete(fixture.fail, "GET /containers/json")
	network, err := dc.GetNetwork(context.Background(), "container-1")
	if err != nil || network.MainPort != "3000/tcp" {
		t.Fatalf("GetNetwork() single-port fallback = %+v, %v", network, err)
	}
}

func TestDockerClientMapsDaemonErrorsAndInvalidImage(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	fixture.fail["GET /images/missing/json"] = http.StatusNotFound
	if _, err := dc.Create(ctx, runtimeio.CreateSandboxRequest{Image: "missing"}); err != ErrImageNotFound {
		t.Fatalf("Create() missing image error = %v, want ErrImageNotFound", err)
	}
	fixture.fail["GET /containers/missing/json"] = http.StatusNotFound
	if _, err := dc.Inspect(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("Inspect() not-found error = %v, want ErrNotFound", err)
	}
	if err := dc.Stop(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("Stop() not-found error = %v, want ErrNotFound", err)
	}
	if _, err := dc.GetNetwork(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("GetNetwork() missing DB record error = %v, want ErrNotFound", err)
	}
	fixture.fail["GET /images/broken/json"] = http.StatusInternalServerError
	if _, err := dc.ImageExists(ctx, "broken"); err == nil {
		t.Fatal("ImageExists() should preserve non-not-found daemon errors")
	}
}

func TestDockerClientShutdownCancelsTimersAndCommands(t *testing.T) {
	dc, _ := newDockerFixture(t)
	dc.scheduleStop("container-1", 60)
	commandCanceled := false
	dc.commands.Store("cmd-shutdown", &runningCommand{sandboxID: "container-1", cancel: func() { commandCanceled = true }})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	dc.Shutdown(ctx)
	if dc.getTimerEntry("container-1") != nil {
		t.Fatal("Shutdown() should remove scheduled timers")
	}
	if !commandCanceled {
		t.Fatal("Shutdown() should cancel running commands")
	}
}

func TestDockerClientPingCacheInvalidationAndStateConflicts(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	if err := dc.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error: %v", err)
	}
	var invalidated []string
	dc.SetCacheInvalidator(func(name string) { invalidated = append(invalidated, name) })
	dc.invalidateCache("missing")
	if len(invalidated) != 0 {
		t.Fatalf("invalidateCache() notified for an unknown id: %v", invalidated)
	}
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", NativeID: "container-1", RuntimeKind: "docker", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	dc.invalidateCache("container-1")
	if len(invalidated) != 1 || invalidated[0] != "demo" {
		t.Fatalf("invalidateCache() names = %v, want [demo]", invalidated)
	}
	if _, err := dc.Start(context.Background(), "container-1"); err != ErrAlreadyRunning {
		t.Fatalf("Start() running sandbox error = %v", err)
	}
	if err := dc.Stop(context.Background(), "container-1"); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if err := dc.Stop(context.Background(), "container-1"); err != ErrAlreadyStopped {
		t.Fatalf("Stop() stopped sandbox error = %v", err)
	}
	if err := dc.RenewExpiration(t.Context(), "container-1", 10); err != ErrNotRunning {
		t.Fatalf("renew stopped sandbox: %v", err)
	}
	if err := dc.Pause(context.Background(), "container-1"); err != ErrNotRunning {
		t.Fatalf("Pause() stopped sandbox error = %v", err)
	}
	fixture.mu.Lock()
	fixture.running, fixture.paused = true, true
	fixture.mu.Unlock()
	if err := dc.Pause(context.Background(), "container-1"); err != ErrAlreadyPaused {
		t.Fatalf("Pause() already-paused error = %v", err)
	}
	if err := dc.Resume(context.Background(), "container-1"); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if err := dc.Resume(context.Background(), "container-1"); err != ErrNotPaused {
		t.Fatalf("Resume() not-paused error = %v", err)
	}
	if err := dc.RenewExpiration(context.Background(), "container-1", 45); err != nil {
		t.Fatalf("RenewExpiration() error: %v", err)
	}
	if dc.getTimerEntry("container-1") == nil {
		t.Fatal("RenewExpiration() did not install a timer")
	}
}

func TestDockerClientCreateAndLifecycleSurfaceDockerFailures(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	fixture.mu.Lock()
	fixture.fail["GET /images/broken/json"] = http.StatusInternalServerError
	fixture.fail["POST /containers/create"] = http.StatusInternalServerError
	fixture.fail["POST /containers/container-1/start"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	if _, err := dc.Create(ctx, runtimeio.CreateSandboxRequest{Image: "broken"}); err == nil {
		t.Fatal("Create() should return image-inspect failures")
	}
	fixture.mu.Lock()
	delete(fixture.fail, "GET /images/broken/json")
	fixture.mu.Unlock()
	if _, err := dc.Create(ctx, runtimeio.CreateSandboxRequest{Image: "alpine"}); err == nil {
		t.Fatal("Create() should return container-create failures")
	}
	fixture.mu.Lock()
	delete(fixture.fail, "POST /containers/create")
	fixture.mu.Unlock()
	if _, err := dc.Create(ctx, runtimeio.CreateSandboxRequest{Image: "alpine"}); err == nil {
		t.Fatal("Create() should return container-start failures")
	}

	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.fail["POST /containers/container-1/stop"] = http.StatusInternalServerError
	fixture.fail["POST /containers/container-1/pause"] = http.StatusInternalServerError
	fixture.fail["POST /containers/container-1/unpause"] = http.StatusInternalServerError
	fixture.fail["POST /containers/container-1/restart"] = http.StatusInternalServerError
	fixture.fail["GET /containers/container-1/json"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	if err := dc.Stop(ctx, "container-1"); err == nil {
		t.Fatal("Stop() should propagate daemon failures")
	}
	if err := dc.Pause(ctx, "container-1"); err == nil {
		t.Fatal("Pause() should propagate daemon failures")
	}
	if err := dc.Resume(ctx, "container-1"); err == nil {
		t.Fatal("Resume() should propagate daemon failures")
	}
	if _, err := dc.Restart(ctx, "container-1"); err == nil {
		t.Fatal("Restart() should propagate daemon failures")
	}
	if err := dc.RenewExpiration(ctx, "container-1", 5); err == nil {
		t.Fatal("RenewExpiration() should propagate inspect failures")
	}
}

func TestDockerClientRemoveAndImageInspectionErrorBranches(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.fail["DELETE /containers/container-1"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	if err := dc.Remove(ctx, "container-1"); err == nil {
		t.Fatal("Remove() should return non-not-found daemon errors")
	}
	fixture.mu.Lock()
	delete(fixture.fail, "DELETE /containers/container-1")
	fixture.fail["DELETE /containers/container-1"] = http.StatusNotFound
	fixture.mu.Unlock()
	if err := dc.Remove(ctx, "container-1"); err != nil {
		t.Fatalf("Remove() should treat Docker not-found as already removed: %v", err)
	}
}

func TestDockerClientTimerExpiryStopsContainer(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	seedDockerLifecycleOwner(t, dc, "container-1")
	dc.scheduleStop("container-1", -1)
	select {
	case <-fixture.stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the timer-triggered Docker stop request to complete")
	}
	// The HTTP fixture signals before the client consumes its response. Wait for
	// expiration to finish confirming the stop before checking tracking cleanup.
	unlock, lockErr := dc.lifecycle.Lock(t.Context(), "container-1")
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	entry := dc.getTimerEntry("container-1")
	unlock()
	if entry != nil {
		t.Fatal("expired timer remained in tracking map after confirmed stop")
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !containsString(fixture.requests, "POST /containers/container-1/stop") {
		t.Fatalf("timer expiration did not stop container; requests: %v", fixture.requests)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
