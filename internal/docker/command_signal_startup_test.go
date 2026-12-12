package docker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"opensbx/internal/sandbox"
)

func TestDockerKillWaitsForWrapperIdentityBeforeCreatingSignalExec(t *testing.T) {
	trace := &execStartupFixture{
		blockPayloadIdentity: true,
		identityEntered:      make(chan struct{}),
		releaseIdentity:      make(chan struct{}),
		payloadRunning:       true,
		payloadWasStarted:    true,
		payloadPID:           4321,
	}
	dc, fixture, command := startFakePayloadExec(t, trace)
	select {
	case <-trace.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not enter its attach barrier")
	}
	trace.releaseStart()
	select {
	case <-trace.identityEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("wrapper did not reach the withheld identity record")
	}
	rc := waitForFakeExecAttached(t, dc, command.ID)
	if !inspectFakePayloadRunning(t, dc) {
		t.Fatal("payload should be Running while its identity record is withheld")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err := dc.KillCommand(ctx, "container-1", command.ID, 15)
	cancel()
	fixture.mu.Lock()
	signals, stillRunning := trace.signalExecCreates, trace.payloadRunning
	fixture.mu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) || signals != 0 || !stillRunning {
		t.Fatalf("pre-identity kill: err=%v helpers=%d payloadRunning=%t; want timeout without signal", err, signals, stillRunning)
	}
	trace.releaseIdentityPreamble()
	select {
	case <-rc.identityReady:
	case <-time.After(time.Second):
		t.Fatal("identity readiness was not published after releasing its record")
	}
	if _, err := dc.KillCommand(context.Background(), "container-1", command.ID, 15); err != nil {
		t.Fatalf("kill after identity became ready: %v", err)
	}
	fixture.mu.Lock()
	signals, stillRunning = trace.signalExecCreates, trace.payloadRunning
	fixture.mu.Unlock()
	if signals != 1 || stillRunning {
		t.Fatalf("post-readiness kill helpers=%d payloadRunning=%t", signals, stillRunning)
	}
}

func TestDockerKillRejectsSignalHelperExitWithoutAck(t *testing.T) {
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
		t.Fatal("payload is not running before missing-ack test")
	}
	fixture.mu.Lock()
	fixture.signalNoAck = true
	fixture.mu.Unlock()
	if _, err := dc.KillCommand(context.Background(), "container-1", command.ID, 15); err == nil || !strings.Contains(err.Error(), "invalid helper acknowledgment") {
		t.Fatalf("missing signal acknowledgment error=%v; helper exit zero must not confirm success", err)
	}
	fixture.mu.Lock()
	creates := trace.signalExecCreates
	targets := append([]int(nil), fixture.signalTargets...)
	fixture.mu.Unlock()
	if creates != 1 || !reflect.DeepEqual(targets, []int{4321}) {
		t.Fatalf("missing-ack helper trace creates=%d targeted guest pids=%v", creates, targets)
	}
}

func TestDockerKillWaitsWhileExecAttachIsUpgradedButPayloadIsNotRunning(t *testing.T) {
	race := execStartupFixture{
		payloadWaitForRunningRelease: true,
		payloadWaitForPIDRelease:     true,
		payloadRunningReady:          make(chan struct{}),
		releasePayloadRunning:        make(chan struct{}),
		payloadPIDReady:              make(chan struct{}),
		releasePayloadPID:            make(chan struct{}),
	}
	dc, fixture, command := startFakePayloadExec(t, &race)
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not enter held ExecAttach start")
	}
	race.releaseStart()
	waitForFakeExecAttached(t, dc, command.ID)
	if running := inspectFakePayloadRunning(t, dc); running {
		t.Fatal("fake Docker reported Running before the release barrier after the 101 upgrade")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := dc.KillCommand(ctx, "container-1", command.ID, 15)
	fixture.mu.Lock()
	inspectCalls, signals := race.payloadInspectCalls, race.signalExecCreates
	fixture.mu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("KillCommand() while payload stayed not-running error=%v; want bounded context deadline", err)
	}
	if inspectCalls == 0 {
		t.Error("KillCommand() did not inspect the original exec while it remained not-running")
	}
	if signals != 0 {
		t.Errorf("KillCommand() dispatched %d native signal execs before Running confirmation", signals)
	}
	race.releaseRunning()
	select {
	case <-race.payloadRunningReady:
	case <-time.After(2 * time.Second):
		t.Fatal("fake payload did not reach Running after the explicit release barrier")
	}
	if !inspectFakePayloadRunning(t, dc) {
		t.Fatal("fake Docker did not report Running after the release barrier")
	}
	state := inspectFakePayload(t, dc)
	if !state.Running || state.PID != 0 {
		t.Fatalf("fake Docker must expose the native startup gap Running=true/PID=0, got Running=%t PID=%d", state.Running, state.PID)
	}
	pidCtx, cancelPID := context.WithTimeout(context.Background(), 150*time.Millisecond)
	_, pidWaitErr := dc.KillCommand(pidCtx, "container-1", command.ID, 15)
	cancelPID()
	fixture.mu.Lock()
	signalsAtZeroPID := race.signalExecCreates
	fixture.mu.Unlock()
	if !errors.Is(pidWaitErr, context.DeadlineExceeded) || signalsAtZeroPID != 0 {
		t.Fatalf("Running=true/PID=0 must remain unkillable until native PID appears: error=%v signal_execs=%d", pidWaitErr, signalsAtZeroPID)
	}
	race.releasePID()
	select {
	case <-race.payloadPIDReady:
	case <-time.After(2 * time.Second):
		t.Fatal("fake native PID did not become ready after the PID release barrier")
	}
	state = inspectFakePayload(t, dc)
	if !state.Running || state.PID == 0 {
		t.Fatalf("fake Docker did not report a positive native startup PID: Running=%t PID=%d", state.Running, state.PID)
	}
	completeCtx, cancelComplete := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelComplete()
	if _, err := dc.KillCommand(completeCtx, "container-1", command.ID, 15); err != nil {
		t.Fatalf("KillCommand() after Running confirmation: %v", err)
	}
	finished, err := dc.WaitCommand(completeCtx, "container-1", command.ID)
	if err != nil || finished.ExitCode == nil || *finished.ExitCode != 143 {
		t.Fatalf("WaitCommand() after confirmed-running kill=%+v err=%v; want exit 143", finished, err)
	}
}

func TestDockerKillReturnsErrCommandFinishedWhenPayloadCompletesBeforeReady(t *testing.T) {
	race := execStartupFixture{payloadFinishOnStart: true}
	dc, fixture, command := startFakePayloadExec(t, &race)
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not enter held ExecAttach start")
	}
	race.releaseStart()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	finished, waitErr := dc.WaitCommand(ctx, "container-1", command.ID)
	if waitErr != nil || finished.ExitCode == nil || *finished.ExitCode != 0 {
		t.Fatalf("payload completion before Running confirmation=%+v err=%v", finished, waitErr)
	}
	if _, err := dc.KillCommand(ctx, "container-1", command.ID, 15); !errors.Is(err, sandbox.ErrCommandFinished) {
		t.Fatalf("KillCommand() on exec completed before readiness error=%v; want ErrCommandFinished", err)
	}
	fixture.mu.Lock()
	signals := race.signalExecCreates
	fixture.mu.Unlock()
	if signals != 0 {
		t.Fatalf("completed-before-ready payload received %d native signal execs", signals)
	}
}
