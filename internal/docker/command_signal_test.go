package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestDockerKillPropagatesOriginalExecInspectFailure(t *testing.T) {
	race := execStartupFixture{}
	dc, fixture, command := startFakePayloadExec(t, &race)
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not enter held ExecAttach start")
	}
	race.releaseStart()
	waitForFakeExecAttached(t, dc, command.ID)
	fixture.mu.Lock()
	fixture.fail["GET /exec/exec-payload/json"] = http.StatusInternalServerError
	fixture.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := dc.KillCommand(ctx, "container-1", command.ID, 15)
	if err == nil || !strings.Contains(err.Error(), "fixture error") {
		t.Fatalf("KillCommand() original ExecInspect error=%v; want propagated inspect failure", err)
	}
	fixture.mu.Lock()
	signals := race.signalExecCreates
	fixture.mu.Unlock()
	if signals != 0 {
		t.Fatalf("original ExecInspect failure dispatched %d signal execs", signals)
	}
}

func TestDockerKillPropagatesSignalStartFailureAndNonzeroExit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		startError bool
		exitCode   int
		want       string
	}{
		{name: "signal ExecStart error", startError: true, want: "500"},
		{name: "signal exec nonzero exit", exitCode: 9, want: "was not confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			race := execStartupFixture{signalExecExitCode: tc.exitCode}
			dc, fixture, command := startFakePayloadExec(t, &race)
			select {
			case <-race.payloadStartEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("payload did not enter held ExecAttach start")
			}
			race.releaseStart()
			waitForFakeExecAttached(t, dc, command.ID)
			if !inspectFakePayloadRunning(t, dc) {
				t.Fatal("payload is not Running before signal failure subtest")
			}
			if tc.startError {
				fixture.mu.Lock()
				fixture.fail["POST /exec/exec-signal/start"] = http.StatusInternalServerError
				fixture.mu.Unlock()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := dc.KillCommand(ctx, "container-1", command.ID, 15)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("KillCommand() signal failure=%v; want error containing %q", err, tc.want)
			}
			fixture.mu.Lock()
			signals := race.signalExecCreates
			payloadRunning := race.payloadRunning
			fixture.mu.Unlock()
			if signals != 1 || !payloadRunning {
				t.Fatalf("failed signal must not report/perform a kill: signal execs=%d payloadRunning=%t", signals, payloadRunning)
			}
		})
	}
}

func TestDockerKillDoesNotConfirmSignalWithoutExactHelperAcknowledgment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(*dockerAPIFixture)
	}{
		{"missing acknowledgment", func(f *dockerAPIFixture) { f.signalNoAck = true }},
		{"wrong guest identity acknowledgment", func(f *dockerAPIFixture) { f.signalHelperStdout = "OPENSBX_SIGNAL 9999 987654 15\n" }},
		{"unexpected helper stderr", func(f *dockerAPIFixture) { f.signalHelperStderr = "warning\n" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &execStartupFixture{}
			dc, fixture, command := startFakePayloadExec(t, trace)
			select {
			case <-trace.payloadStartEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("payload did not enter its attach barrier")
			}
			trace.releaseStart()
			waitForFakeExecAttached(t, dc, command.ID)
			if !inspectFakePayloadRunning(t, dc) {
				t.Fatal("payload is not running before invalid-ack signal case")
			}
			fixture.mu.Lock()
			tc.config(fixture)
			fixture.mu.Unlock()
			if _, err := dc.KillCommand(context.Background(), "container-1", command.ID, 15); err == nil || !strings.Contains(err.Error(), "invalid helper acknowledgment") {
				t.Fatalf("invalid signal helper response = %v; must not confirm success", err)
			}
			fixture.mu.Lock()
			created := trace.signalExecCreates
			targets := append([]int(nil), fixture.signalTargets...)
			fixture.mu.Unlock()
			if created != 1 || !reflect.DeepEqual(targets, []int{4321}) {
				t.Fatalf("invalid-ack native helper trace creates=%d targeted guest pids=%v", created, targets)
			}
		})
	}
}

func TestDockerKillUsesGuestIdentityAndPreservesWrappedExecData(t *testing.T) {
	trace := &execStartupFixture{guestPID: 7777, guestStart: 555123}
	cwd := "/work/with spaces"
	payload := []string{"node", "-e", "emit (a|b)[x]+?\\$HOME 'single' \"double\" `ticks`", "", "--help", "line\nnext", "$(touch /tmp/not-executed)"}
	env := map[string]string{"ENV": "hook; value", "BASH_ENV": "hook $(false)", "A_KEY": "value; $(false) 'quoted'"}
	dc, fixture, command := startFakeCommandExecWithImageEnv(t, trace, runtimeio.ExecCommandRequest{Command: payload[0], Args: payload[1:], Cwd: cwd, Env: env}, []string{"BASE=image", "A_KEY=container"})
	select {
	case <-trace.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("wrapped payload did not enter its deterministic attach barrier")
	}
	trace.releaseStart()
	rc := waitForFakeExecAttached(t, dc, command.ID)
	if pid, start, err := dc.waitGuestIdentity(context.Background(), rc); err != nil || pid != 7777 || start != 555123 {
		t.Fatalf("published wrapped guest identity = %d/%d err=%v", pid, start, err)
	}
	if host := inspectFakePayload(t, dc); host.PID != 4321 || host.PID == 7777 {
		t.Fatalf("fixture must distinguish Docker host startup PID from guest identity: %+v", host)
	}

	// Create a live sibling with the same guest argv but a distinct identity.
	const siblingID = "cmd-identical-sibling"
	argsJSON, _ := json.Marshal(payload[1:])
	if err := dc.repo.SaveCommand(database.Command{ID: siblingID, SandboxID: "container-1", Name: payload[0], Args: string(argsJSON)}); err != nil {
		t.Fatal(err)
	}
	siblingDone := make(chan struct{})
	siblingAttached := make(chan struct{})
	close(siblingAttached)
	sibling := &runningCommand{execID: "exec-sibling", sandboxID: "container-1", cmd: append([]string(nil), payload...), cancel: func() {}, stdout: newRingBuffer(32), stderr: newRingBuffer(32), done: siblingDone, attached: siblingAttached}
	setFakeGuestIdentity(sibling, 8888, 555124, nil)
	dc.commands.Store(siblingID, sibling)
	fixture.mu.Lock()
	fixture.guestProcesses[8888] = fakeGuestProcess{Start: 555124, Running: true}
	fixture.mu.Unlock()

	if _, err := dc.KillCommand(context.Background(), "container-1", command.ID, 15); err != nil {
		t.Fatalf("KillCommand() for one identical-argv command: %v", err)
	}
	finished, err := dc.WaitCommand(context.Background(), "container-1", command.ID)
	if err != nil || finished.ExitCode == nil || *finished.ExitCode != 143 {
		t.Fatalf("selected command terminal detail=%+v err=%v; want SIGTERM exit", finished, err)
	}
	fixture.mu.Lock()
	selected, siblingState := fixture.guestProcesses[7777], fixture.guestProcesses[8888]
	targets := append([]int(nil), fixture.signalTargets...)
	creates := append([]dockerExecCreate(nil), fixture.execCreates...)
	fixture.mu.Unlock()
	if selected.Running || !siblingState.Running || !reflect.DeepEqual(targets, []int{7777}) {
		t.Fatalf("signal isolation failed: selected=%+v sibling=%+v targets=%v", selected, siblingState, targets)
	}

	var probe, wrapped, signal *dockerExecCreate
	for i := range creates {
		record := &creates[i]
		switch record.Kind {
		case "probe":
			probe = record
		case "payload":
			wrapped = record
		case "signal":
			signal = record
		}
	}
	if probe == nil || wrapped == nil || signal == nil {
		t.Fatalf("native helper roles were not distinguished: %#v", creates)
	}
	internalEnv := []string{"A_KEY=value; $(false) 'quoted'", "ENV=", "BASH_ENV="}
	if probe.Cmd[2] != identityProbeScript || probe.Cmd[3] != "opensbx-probe" || probe.Cmd[4] != command.ID || probe.WorkingDir != cwd || !reflect.DeepEqual(probe.Env, internalEnv) {
		t.Fatalf("probe exec lost nonce/cwd contract: %+v", *probe)
	}
	if wrapped.Cmd[3] != "opensbx-command" || wrapped.Cmd[4] != command.ID || wrapped.WorkingDir != cwd || wrapped.Cmd[2] != identityWrapperScript {
		t.Fatalf("wrapped payload helper metadata changed: %+v", *wrapped)
	}
	separator := -1
	for i, arg := range wrapped.Cmd {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || !reflect.DeepEqual(wrapped.Cmd[separator+1:], payload) {
		t.Fatalf("guest argv after wrapper separator = %#v, want %#v", wrapped.Cmd[separator+1:], payload)
	}
	if !reflect.DeepEqual(wrapped.Cmd[5:separator], []string{"A_KEY=value; $(false) 'quoted'", "BASE=image", "BASH_ENV=hook $(false)", "ENV=hook; value"}) {
		t.Fatalf("wrapper did not carry the effective sorted original environment as data: %#v", wrapped.Cmd[5:separator])
	}
	for _, untrusted := range []string{payload[2], payload[4], payload[5], env["A_KEY"], env["ENV"], env["BASH_ENV"]} {
		if strings.Contains(wrapped.Cmd[2], untrusted) {
			t.Fatalf("untrusted argument/environment was interpolated into wrapper source: %q", untrusted)
		}
	}
	if !reflect.DeepEqual(wrapped.Env, internalEnv) {
		t.Fatalf("internal payload hook-suppression environment = %#v", wrapped.Env)
	}
	if signal.Cmd[3] != "opensbx-signal" || !reflect.DeepEqual(signal.Cmd[4:], []string{"7777", "555123", "15"}) || !reflect.DeepEqual(signal.Env, []string{"ENV=", "BASH_ENV="}) {
		t.Fatalf("signal helper did not carry the one verified guest identity: %+v", *signal)
	}
	if strings.Contains(signal.Cmd[2], payload[2]) || strings.Contains(signal.Cmd[2], env["A_KEY"]) {
		t.Fatal("payload-controlled text was interpolated into signal helper source")
	}
}

func TestDockerKillRejectsInvalidSignalsBeforeNativeExec(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	for _, signal := range []int{0, -1, 65} {
		t.Run(fmt.Sprintf("signal_%d", signal), func(t *testing.T) {
			_, err := dc.KillCommand(context.Background(), "container-1", "missing-command", signal)
			if !errors.Is(err, sandbox.ErrInvalidInput) {
				t.Fatalf("KillCommand(signal=%d) error=%v; want ErrInvalidInput before command lookup", signal, err)
			}
		})
	}
	fixture.mu.Lock()
	requests := append([]string(nil), fixture.requests...)
	fixture.mu.Unlock()
	if len(requests) != 0 {
		t.Fatalf("invalid signals caused native Docker requests: %v", requests)
	}
}

func TestDockerKillPropagatesSignalStreamContextCancellation(t *testing.T) {
	race := execStartupFixture{
		blockSignalAttach:   true,
		signalAttachEntered: make(chan struct{}),
		releaseSignalAttach: make(chan struct{}),
	}
	dc, fixture, command := startFakePayloadExec(t, &race)
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not enter held ExecAttach start")
	}
	race.releaseStart()
	waitForFakeExecAttached(t, dc, command.ID)
	if !inspectFakePayloadRunning(t, dc) {
		t.Fatal("payload is not Running before signal-stream cancellation test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := dc.KillCommand(ctx, "container-1", command.ID, 15)
		done <- err
	}()
	select {
	case <-race.signalAttachEntered:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("signal exec did not reach the deterministic blocked output stream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("KillCommand() canceled signal stream error=%v; want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("KillCommand() did not return promptly after signal stream cancellation")
	}
	fixture.mu.Lock()
	payloadRunning := race.payloadRunning
	fixture.mu.Unlock()
	if !payloadRunning {
		t.Error("canceling the signal stream also canceled the original payload")
	}
}
