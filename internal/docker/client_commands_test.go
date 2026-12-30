package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestDockerStatsCounterReset(t *testing.T) {
	for _, tc := range []struct {
		total, system uint64
		want          float64
	}{
		{1e9, 3e9, 0},     // Guest counter reset.
		{1 << 62, 1e9, 0}, // System counter reset.
		{3e9, 2e9, 0},
		{3e9, 3e9, 100},
	} {
		c, f := newOwnedFixture(t)
		f.statsBody = fmt.Sprintf(`{
			"cpu_stats":{"cpu_usage":{"total_usage":%d},"system_cpu_usage":%d,"online_cpus":1},
			"precpu_stats":{"cpu_usage":{"total_usage":2000000000},"system_cpu_usage":2000000000}
		}`, tc.total, tc.system)
		stats, err := c.Stats(t.Context(), f.containerID)
		if err != nil || stats.CPU != tc.want {
			t.Fatalf("total=%d system=%d: got CPU %v, %v; want %v", tc.total, tc.system, stats.CPU, err, tc.want)
		}
	}
}

func TestDockerStatsSumsInterfaceCounters(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.statsBody = `{"cpu_stats":{"cpu_usage":{"total_usage":12345}},"networks":{"eth0":{"rx_bytes":22,"tx_bytes":4},"eth1":{"rx_bytes":31,"tx_bytes":5}}}`
	got, err := c.usage(t.Context(), f.containerID)
	if err != nil || *got.Counters.CPUNS != 12345 || *got.Counters.RXBytes != 53 || *got.Counters.TXBytes != 9 {
		t.Fatalf("unexpected cumulative counters: %+v, %v", got, err)
	}
	f.statsBody = `{"networks":{"eth0":{"rx_bytes":18446744073709551615},"eth1":{"rx_bytes":1}}}`
	if _, err := c.usage(t.Context(), f.containerID); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("expected overflow to discard sample, got %v", err)
	}
}

func TestDockerClientStatsAndCommandPersistence(t *testing.T) {
	dc, _ := newOwnedFixture(t)
	ctx := context.Background()
	stats, err := dc.Stats(ctx, "container-1")
	if err != nil || stats.CPU != 40 || stats.Memory.Usage != 50 || stats.Memory.Percent != 50 || stats.PIDs != 7 {
		t.Fatalf("Stats() = %+v, %v", stats, err)
	}
	if err := dc.repo.SaveCommand(database.Command{ID: "cmd-1", SandboxID: "container-1", Name: "echo", Args: `["hi"]`, StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := dc.GetCommand(ctx, "container-1", "cmd-1")
	if err != nil || got.Name != "echo" || len(got.Args) != 1 || got.Args[0] != "hi" {
		t.Fatalf("GetCommand() = %+v, %v", got, err)
	}
	if _, err := dc.GetCommand(ctx, "container-1", "absent"); err != ErrCommandNotFound {
		t.Fatalf("GetCommand() unknown id error = %v", err)
	}
	if _, err := dc.GetCommand(ctx, "other-sandbox", "cmd-1"); err != ErrCommandNotFound {
		t.Fatalf("GetCommand() wrong sandbox error = %v", err)
	}
	commands, _, err := dc.ListCommands(ctx, "container-1", sandbox.CommandPage{Limit: 50})
	if err != nil || len(commands) != 1 || commands[0].ID != "cmd-1" {
		t.Fatalf("ListCommands() = %+v, %v", commands, err)
	}
	if _, err := dc.WaitCommand(ctx, "container-1", "cmd-1"); err == nil {
		t.Fatal("wait without an observer or a persisted exit should fail")
	}
	if err := dc.repo.UpdateCommandFinished("cmd-1", 0, 2); err != nil {
		t.Fatal(err)
	}
	finished, err := dc.WaitCommand(ctx, "container-1", "cmd-1")
	if err != nil || finished.Name != "echo" {
		t.Fatalf("WaitCommand() for already completed record = %+v, %v", finished, err)
	}
	if err := dc.repo.SaveCommand(database.Command{ID: "bad-args", SandboxID: "container-1", Args: "not-json"}); err != nil {
		t.Fatal(err)
	}
	badArgs, err := dc.GetCommand(ctx, "container-1", "bad-args")
	if err != nil || len(badArgs.Args) != 0 {
		t.Fatalf("GetCommand() invalid stored args = %+v, %v", badArgs, err)
	}
}

func TestDockerClientExecWaitLogsAndFileOperations(t *testing.T) {
	dc, fixture := newOwnedFixture(t)
	ctx := context.Background()
	started, err := dc.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo", Args: []string{"hello"}, Cwd: "/work", Env: map[string]string{"K": "V"}})
	if err != nil || started.ID == "" || started.Name != "echo" {
		t.Fatalf("ExecCommand() = %+v, %v", started, err)
	}
	completed, err := dc.WaitCommand(ctx, "container-1", started.ID)
	if err != nil || completed.ExitCode == nil || *completed.ExitCode != 0 {
		t.Fatalf("WaitCommand() = %+v, %v", completed, err)
	}
	logs, err := dc.GetCommandLogs(ctx, "container-1", started.ID)
	if err != nil || logs.Stdout != "output\n" || logs.Stderr != "warning\n" {
		t.Fatalf("GetCommandLogs() = %+v, %v", logs, err)
	}
	stdout, stderr, err := dc.StreamCommandLogs(ctx, "container-1", started.ID)
	if err != nil {
		t.Fatalf("StreamCommandLogs() error: %v", err)
	}
	defer stdout.Close()
	defer stderr.Close()
	out, _ := io.ReadAll(stdout)
	errOut, _ := io.ReadAll(stderr)
	if string(out) != "output\n" || string(errOut) != "warning\n" {
		t.Fatalf("stream logs stdout/stderr = %q/%q", out, errOut)
	}

	if content, err := dc.ReadFile(ctx, "container-1", "/work/a.txt"); err != nil || content != "output\n" {
		t.Fatalf("ReadFile() = %q, %v", content, err)
	}
	if err := dc.WriteFile(ctx, "container-1", "/work/a.txt", "written bytes"); err != nil {
		t.Fatalf("WriteFile() error: %v", err)
	}
	if err := dc.DeleteFile(ctx, "container-1", "/work/a.txt"); err != nil {
		t.Fatalf("DeleteFile() error: %v", err)
	}
	if output, err := dc.ListDir(ctx, "container-1", "/work"); err != nil || output != "output\n" {
		t.Fatalf("ListDir() = %q, %v", output, err)
	}
	fixture.mu.Lock()
	input := append([]byte(nil), fixture.stdin...)
	fixture.mu.Unlock()
	if !bytes.Contains(input, []byte("written bytes")) {
		fixture.mu.Lock()
		requests := append([]string(nil), fixture.requests...)
		execOptions := append([]string(nil), fixture.execOptions...)
		fixture.mu.Unlock()
		t.Fatalf("Docker exec fixture did not receive file content on stdin: %q; requests: %v; exec options: %v", input, requests, execOptions)
	}
}

func TestDockerClientCommandStateErrorsAndContextCancellation(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	seedDockerLifecycleOwner(t, dc, "container-1")
	fixture.running = false
	if _, err := dc.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo"}); err != ErrNotRunning {
		t.Fatalf("ExecCommand() stopped sandbox error = %v", err)
	}
	if err := dc.repo.SaveCommand(database.Command{ID: "cmd-1", SandboxID: "container-1", Name: "sleep"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.KillCommand(ctx, "container-1", "absent", 15); err != ErrCommandNotFound {
		t.Fatalf("KillCommand() unknown id error = %v", err)
	}
	if _, err := dc.KillCommand(ctx, "container-1", "cmd-1", 15); err != ErrCommandFinished {
		t.Fatalf("KillCommand() without live process error = %v", err)
	}
	stdout := newRingBuffer(32)
	stderr := newRingBuffer(32)
	stdout.Write([]byte("live"))
	dc.commands.Store("cmd-live", &runningCommand{sandboxID: "container-1", stdout: stdout, stderr: stderr, done: make(chan struct{}), cancel: func() {}})
	if _, _, err := dc.StreamCommandLogs(ctx, "elsewhere", "cmd-live"); err != ErrCommandNotFound {
		t.Fatalf("StreamCommandLogs() wrong sandbox error = %v", err)
	}
	if _, err := dc.GetCommandLogs(ctx, "elsewhere", "cmd-live"); err != ErrCommandNotFound {
		t.Fatalf("GetCommandLogs() wrong sandbox error = %v", err)
	}
	if _, _, err := dc.StreamCommandLogs(ctx, "container-1", "absent"); err != ErrCommandNotFound {
		t.Fatalf("StreamCommandLogs() missing id error = %v", err)
	}
	if _, err := dc.GetCommandLogs(ctx, "container-1", "absent"); err != ErrCommandNotFound {
		t.Fatalf("GetCommandLogs() missing id error = %v", err)
	}
	reader, _, err := dc.StreamCommandLogs(ctx, "container-1", "cmd-live")
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 4)
	if n, err := reader.Read(data); err != nil || string(data[:n]) != "live" {
		t.Fatalf("StreamCommandLogs() live data = %q, %v", data[:n], err)
	}
	_ = reader.Close()

	ctxCanceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := dc.WaitCommand(ctxCanceled, "container-1", "cmd-live"); err == nil {
		t.Fatal("WaitCommand() should honor a canceled context")
	}
	if _, err := dc.WaitCommand(ctxCanceled, "other-sandbox", "cmd-live"); err != ErrCommandNotFound {
		t.Fatalf("WaitCommand() must reject a foreign command before waiting: %v", err)
	}
	command, _ := dc.commands.Load("cmd-live")
	close(command.(*runningCommand).done)
	if _, err := dc.WaitCommand(ctx, "other-sandbox", "cmd-live"); err != ErrCommandNotFound {
		t.Fatalf("WaitCommand() wrong sandbox error = %v", err)
	}

	fixture.mu.Lock()
	fixture.fail["GET /containers/container-1/json"] = http.StatusNotFound
	fixture.mu.Unlock()
	if _, err := dc.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo"}); err != ErrNotFound {
		t.Fatalf("ExecCommand() missing sandbox error = %v", err)
	}
}

func TestDockerClientStatsAndExecErrorBranches(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	ctx := context.Background()
	seedDockerLifecycleOwner(t, dc, "container-1")
	fixture.mu.Lock()
	fixture.statsBody = "not-json"
	fixture.mu.Unlock()
	if _, err := dc.Stats(ctx, "container-1"); err == nil || !strings.Contains(err.Error(), "decode stats") {
		t.Fatalf("Stats() invalid JSON error = %v", err)
	}
	fixture.mu.Lock()
	fixture.statsBody = ""
	fixture.running = true
	fixture.fail["POST /containers/container-1/exec"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	if _, err := dc.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo"}); err == nil {
		t.Fatal("ExecCommand() should surface exec-create failures")
	}
	fixture.mu.Lock()
	delete(fixture.fail, "POST /containers/container-1/exec")
	fixture.fail["POST /exec/exec-1/start"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	command, err := dc.ExecCommand(ctx, "container-1", runtimeio.ExecCommandRequest{Command: "echo"})
	if err != nil {
		t.Fatalf("ExecCommand() should return a command even if attach fails asynchronously: %v", err)
	}
	finished, err := dc.WaitCommand(ctx, "container-1", command.ID)
	if err == nil || finished.ExitCode != nil || finished.FinishedAt != nil {
		t.Fatalf("WaitCommand() after attach failure = %+v, %v", finished, err)
	}
	row, err := dc.repo.FindCommandByID(command.ID)
	if err != nil || row == nil || row.ExitCode != nil || row.FinishedAt != nil {
		t.Fatalf("attach failure persisted a terminal result: %+v, %v", row, err)
	}
	if err := dc.WriteFile(ctx, "container-1", "/x", "y"); err == nil {
		t.Fatal("WriteFile() should return exec-create failures")
	}
}

func TestDockerClientKillRunningCommand(t *testing.T) {
	dc, fixture := newOwnedFixture(t)
	race := &execStartupFixture{
		payloadStartEntered: make(chan struct{}),
		releasePayloadStart: make(chan struct{}),
		payloadStarted:      make(chan struct{}),
		payloadStartFailed:  make(chan struct{}),
		finishPayload:       make(chan struct{}),
		payloadRunning:      true,
		payloadWasStarted:   true,
		payloadPID:          4321,
	}
	fixture.mu.Lock()
	fixture.execStartup = race
	fixture.mu.Unlock()
	ctx := context.Background()
	if err := dc.repo.SaveCommand(database.Command{ID: "cmd-live", SandboxID: "container-1", Name: "sleep", Args: `["30"]`}); err != nil {
		t.Fatal(err)
	}
	stdout, stderr := newRingBuffer(32), newRingBuffer(32)
	attached := make(chan struct{})
	close(attached)
	rc := &runningCommand{execID: "exec-payload", sandboxID: "container-1", cmd: []string{"sleep", "30"}, cancel: func() {}, stdout: stdout, stderr: stderr, done: make(chan struct{}), attached: attached}
	setFakeGuestIdentity(rc, 4321, 987654, nil)
	dc.commands.Store("cmd-live", rc)
	if _, err := dc.KillCommand(ctx, "container-1", "cmd-live", 15); err != nil {
		t.Fatalf("KillCommand() running command error: %v", err)
	}
	fixture.mu.Lock()
	signalExecCreates, prematureSignals := race.signalExecCreates, race.prematureSignals
	fixture.mu.Unlock()
	if signalExecCreates != 1 || prematureSignals != 0 {
		t.Fatalf("KillCommand() issued signal before the original exec was running: creates=%d premature=%d", signalExecCreates, prematureSignals)
	}
}
