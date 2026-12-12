package docker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

func TestDockerKillRejectsPreCanceledContextAndWrongSandboxBeforeExec(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	rc := &runningCommand{
		execID:    "exec-payload",
		sandboxID: "container-1",
		cmd:       []string{"sleep", "30"},
		cancel:    func() {},
		stdout:    newRingBuffer(32),
		stderr:    newRingBuffer(32),
		done:      make(chan struct{}),
		attached:  make(chan struct{}),
	}
	dc.commands.Store("cmd-live", rc)
	if _, err := dc.KillCommand(context.Background(), "other-container", "cmd-live", 15); !errors.Is(err, sandbox.ErrCommandNotFound) {
		t.Fatalf("KillCommand() wrong sandbox error=%v; want ErrCommandNotFound", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dc.KillCommand(ctx, "container-1", "cmd-live", 15); !errors.Is(err, context.Canceled) {
		t.Fatalf("KillCommand() precanceled context error=%v; want context.Canceled", err)
	}
	fixture.mu.Lock()
	requests := append([]string(nil), fixture.requests...)
	fixture.mu.Unlock()
	if len(requests) != 0 {
		t.Fatalf("rejected KillCommand calls issued native Docker requests: %v", requests)
	}
}

func TestDockerKillReturnsErrCommandFinishedWhenDoneClosesBeforeFinishedFlag(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	race := &execStartupFixture{
		payloadStartEntered: make(chan struct{}),
		releasePayloadStart: make(chan struct{}),
		payloadStarted:      make(chan struct{}),
		payloadStartFailed:  make(chan struct{}),
		finishPayload:       make(chan struct{}),
		payloadRunning:      false,
		payloadWasStarted:   true,
		payloadPID:          4321,
		payloadExitCode:     143,
	}
	fixture.mu.Lock()
	fixture.execStartup = race
	fixture.mu.Unlock()
	if state := inspectFakePayload(t, dc); state.Running || state.PID == 0 {
		t.Fatalf("finished fake exec should show Running=false with retained PID, got Running=%t PID=%d", state.Running, state.PID)
	}
	done := make(chan struct{})
	close(done)
	dc.commands.Store("cmd-done", &runningCommand{
		execID:    "exec-payload",
		sandboxID: "container-1",
		cmd:       []string{"sleep", "30"},
		cancel:    func() {},
		stdout:    newRingBuffer(32),
		stderr:    newRingBuffer(32),
		done:      done,
		attached:  make(chan struct{}),
	})
	if _, err := dc.KillCommand(context.Background(), "container-1", "cmd-done", 15); !errors.Is(err, sandbox.ErrCommandFinished) {
		t.Fatalf("KillCommand() completed exec error=%v; want ErrCommandFinished", err)
	}
	fixture.mu.Lock()
	signals := race.signalExecCreates
	fixture.mu.Unlock()
	if signals != 0 {
		t.Fatalf("completed exec received %d native signal commands", signals)
	}
}

func TestDockerKillHonorsContextWhileWaitingForPayloadCompletion(t *testing.T) {
	dc, fixture := newDockerFixture(t)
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
	attached := make(chan struct{})
	close(attached)
	dc.commands.Store("cmd-running", &runningCommand{
		execID:    "exec-payload",
		sandboxID: "container-1",
		cmd:       []string{"sleep", "30"},
		cancel:    func() {},
		stdout:    newRingBuffer(32),
		stderr:    newRingBuffer(32),
		done:      make(chan struct{}),
		attached:  attached,
	})
	if value, ok := dc.commands.Load("cmd-running"); ok {
		setFakeGuestIdentity(value.(*runningCommand), 4321, 987654, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := dc.KillCommand(ctx, "container-1", "cmd-running", 15); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("KillCommand() completion wait error=%v; want context.DeadlineExceeded", err)
	}
	fixture.mu.Lock()
	signals := race.signalExecCreates
	fixture.mu.Unlock()
	if signals != 1 {
		t.Fatalf("confirmed-running target should receive one signal before bounded completion wait; got %d", signals)
	}
}

func TestDockerKillWaitsForPayloadExecStartAndHonorsCancellation(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	race := &execStartupFixture{
		payloadStartEntered: make(chan struct{}),
		releasePayloadStart: make(chan struct{}),
		payloadStarted:      make(chan struct{}),
		payloadStartFailed:  make(chan struct{}),
		finishPayload:       make(chan struct{}),
	}
	fixture.mu.Lock()
	fixture.execStartup = race
	fixture.mu.Unlock()
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	command, err := dc.ExecCommand(context.Background(), "container-1", runtimeio.ExecCommandRequest{Command: "sleep", Args: []string{"3600"}})
	if err != nil {
		t.Fatalf("start payload command: %v", err)
	}
	var releaseStartOnce sync.Once
	releasePayloadStart := func() { releaseStartOnce.Do(func() { close(race.releasePayloadStart) }) }
	finishPayload := func() { race.finishOnce.Do(func() { close(race.finishPayload) }) }
	defer func() {
		releasePayloadStart()
		finishPayload()
	}()
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload ExecAttach did not enter the deterministic blocked start barrier")
	}

	killCtx, cancelKill := context.WithTimeout(context.Background(), 250*time.Millisecond)
	killDone := make(chan struct {
		command runtimeio.CommandDetail
		err     error
	}, 1)
	killCallStarted := make(chan struct{})
	go func() {
		close(killCallStarted)
		result, err := dc.KillCommand(killCtx, "container-1", command.ID, 15)
		killDone <- struct {
			command runtimeio.CommandDetail
			err     error
		}{result, err}
	}()
	<-killCallStarted
	var firstKill struct {
		command runtimeio.CommandDetail
		err     error
	}
	firstKillReturned := false
	select {
	case firstKill = <-killDone:
		firstKillReturned = true
	case <-time.After(2 * time.Second):
	}
	cancelKill()
	fixture.mu.Lock()
	signalsBeforePayloadStarted := race.signalExecCreates
	fixture.mu.Unlock()

	// Allow the original exec-start to acknowledge Running only after the
	// cancellation attempt has returned; then exercise the successful kill path.
	releasePayloadStart()
	select {
	case <-race.payloadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not reach the fake Docker Running state after releasing start")
	}
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), time.Second)
	inspect, inspectErr := dc.cli.ExecInspect(inspectCtx, "exec-payload", moby.ExecInspectOptions{})
	inspectCancel()
	if inspectErr != nil || !inspect.Running {
		t.Fatalf("fake Docker payload inspect Running=%t err=%v; want Running=true before the successful kill", inspect.Running, inspectErr)
	}
	completionCtx, cancelCompletion := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCompletion()
	killed, successfulKillErr := dc.KillCommand(completionCtx, "container-1", command.ID, 15)
	finished, waitErr := dc.WaitCommand(completionCtx, "container-1", command.ID)
	fixture.mu.Lock()
	signalExecCreates := race.signalExecCreates
	prematureSignals := race.prematureSignals
	fixture.mu.Unlock()

	if !firstKillReturned || !errors.Is(firstKill.err, context.DeadlineExceeded) || signalsBeforePayloadStarted != 0 || prematureSignals != 0 {
		t.Errorf("canceled pre-start kill returned=%t err=%v signal_exec_creates_before_running=%d premature_signals=%d; want deadline error and no native signal", firstKillReturned, firstKill.err, signalsBeforePayloadStarted, prematureSignals)
	}
	if successfulKillErr != nil {
		t.Errorf("kill after payload Running confirmation: %v", successfulKillErr)
	}
	if waitErr != nil || finished.ExitCode == nil || *finished.ExitCode != 143 {
		t.Errorf("payload completion after confirmed-running kill=%+v err=%v; want exit 143", finished, waitErr)
	}
	if signalExecCreates != 1 {
		t.Errorf("native signal exec count=%d; want exactly one after the payload was Running", signalExecCreates)
	}
	_ = killed
}

func TestDockerKillDoesNotSignalOrReportSuccessWhenPayloadAttachStartFails(t *testing.T) {
	dc, fixture := newDockerFixture(t)
	race := &execStartupFixture{
		payloadStartEntered: make(chan struct{}),
		releasePayloadStart: make(chan struct{}),
		payloadStarted:      make(chan struct{}),
		payloadStartFailed:  make(chan struct{}),
		finishPayload:       make(chan struct{}),
		payloadStartFailure: true,
	}
	fixture.mu.Lock()
	fixture.execStartup = race
	fixture.mu.Unlock()
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	command, err := dc.ExecCommand(context.Background(), "container-1", runtimeio.ExecCommandRequest{Command: "sleep", Args: []string{"3600"}})
	if err != nil {
		t.Fatalf("create payload exec: %v", err)
	}
	var releaseStartOnce sync.Once
	releasePayloadStart := func() { releaseStartOnce.Do(func() { close(race.releasePayloadStart) }) }
	defer releasePayloadStart()
	select {
	case <-race.payloadStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("payload ExecAttach did not enter the deterministic blocked start barrier")
	}

	killCtx, cancelKill := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelKill()
	killDone := make(chan struct {
		command runtimeio.CommandDetail
		err     error
	}, 1)
	go func() {
		result, err := dc.KillCommand(killCtx, "container-1", command.ID, 15)
		killDone <- struct {
			command runtimeio.CommandDetail
			err     error
		}{result, err}
	}()
	releasePayloadStart()
	select {
	case <-race.payloadStartFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("fake Docker did not return the scripted payload attach failure")
	}
	var killResult struct {
		command runtimeio.CommandDetail
		err     error
	}
	select {
	case killResult = <-killDone:
	case <-time.After(2 * time.Second):
		t.Fatal("KillCommand hung after payload ExecAttach failed")
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	finished, waitErr := dc.WaitCommand(waitCtx, "container-1", command.ID)
	fixture.mu.Lock()
	signalExecCreates := race.signalExecCreates
	fixture.mu.Unlock()
	if killResult.err == nil && (killResult.command.ExitCode == nil || *killResult.command.ExitCode == 0) {
		t.Errorf("KillCommand falsely reported successful kill after payload attach failure: %+v", killResult.command)
	}
	if signalExecCreates != 0 {
		t.Errorf("KillCommand dispatched %d native signal execs despite payload attach failure", signalExecCreates)
	}
	if waitErr != nil || finished.ExitCode == nil || *finished.ExitCode != -1 {
		t.Errorf("failed payload command terminal status=%+v err=%v; want bounded nonzero attach failure", finished, waitErr)
	}
}
