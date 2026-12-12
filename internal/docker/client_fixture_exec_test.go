package docker

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"

	moby "github.com/moby/moby/client"
)

func (f *dockerAPIFixture) serveExecAttach(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if r.Header.Get("Upgrade") != "tcp" {
		_, _ = rw.WriteString("HTTP/1.1 400 Bad Request\r\n\r\n")
		_ = rw.Flush()
		return
	}
	f.mu.Lock()
	attachBody := f.attachBody
	stdoutOverride := append([]byte(nil), f.directExecStdout...)
	stderrOverride := append([]byte(nil), f.directExecStderr...)
	blockEntered, blockRelease := f.directExecBlockEntered, f.directExecBlockRelease
	f.mu.Unlock()
	f.mu.Lock()
	readStdin := f.execStdin
	f.mu.Unlock()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	_ = rw.Flush()
	if readStdin {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		input, _ := io.ReadAll(rw.Reader)
		f.mu.Lock()
		f.stdin = append(f.stdin, input...)
		f.mu.Unlock()
	}
	stdout := []byte("output\n")
	stderr := []byte("warning\n")
	if attachBody != "" {
		_, _ = rw.WriteString(attachBody)
		_ = rw.Flush()
		return
	}
	if blockEntered != nil {
		close(blockEntered)
		select {
		case <-blockRelease:
		case <-r.Context().Done():
			return
		}
	}
	if stdoutOverride != nil {
		stdout = stdoutOverride
	}
	if stderrOverride != nil {
		stderr = stderrOverride
	}
	for _, stream := range []struct {
		id   byte
		data []byte
	}{{1, stdout}, {2, stderr}} {
		frame := make([]byte, 8+len(stream.data))
		frame[0] = stream.id
		binary.BigEndian.PutUint32(frame[4:8], uint32(len(stream.data)))
		copy(frame[8:], stream.data)
		_, _ = rw.Write(frame)
	}
	_ = rw.Flush()
}

func (f *dockerAPIFixture) serveExecStart(w http.ResponseWriter, r *http.Request, execID string) {
	f.mu.Lock()
	trace := f.execStartup
	record, known := f.execRecords[execID]
	f.mu.Unlock()
	if !known {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"exec not found"}`))
		return
	}
	switch record.Kind {
	case "probe":
		f.mu.Lock()
		startStatus := f.probeStartStatus
		f.mu.Unlock()
		if startStatus != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(startStatus)
			_, _ = w.Write([]byte(`{"message":"fixture identity probe ExecStart failure"}`))
			return
		}
		f.serveIdentityProbeAttach(w, r, execID, record)
	case "payload":
		if trace != nil {
			f.serveStartupPayload(w, r, trace, record)
		} else {
			f.serveWrappedPayloadAttach(w, r, execID, record)
		}
	case "signal":
		f.mu.Lock()
		blockSignalAttach := trace != nil && trace.blockSignalAttach
		f.mu.Unlock()
		if blockSignalAttach {
			f.serveBlockedSignalAttach(w, r, trace, record)
		} else {
			f.serveIdentitySignalAttach(w, r, execID, record, trace)
		}
	case "direct":
		f.serveExecAttach(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"exec not found"}`))
	}
}

func (f *dockerAPIFixture) hijackExecAttach(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, bool) {
	_, _ = io.Copy(io.Discard, r.Body)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return nil, nil, false
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, false
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	_ = rw.Flush()
	return conn, rw, true
}

func writeExecFrames(rw *bufio.ReadWriter, stdout, stderr []byte) {
	for _, stream := range []struct {
		id   byte
		data []byte
	}{{1, stdout}, {2, stderr}} {
		if len(stream.data) == 0 {
			continue
		}
		_, _ = rw.Write(dockerOutputFrame(stream.id, stream.data))
	}
	_ = rw.Flush()
}

func (f *dockerAPIFixture) serveIdentityProbeAttach(w http.ResponseWriter, r *http.Request, execID string, record dockerExecRecord) {
	conn, rw, ok := f.hijackExecAttach(w, r)
	if !ok {
		return
	}
	defer conn.Close()
	f.mu.Lock()
	stdout, stderr, exitCode := f.probeStdout, f.probeStderr, f.probeExitCode
	blockProbe, entered := f.probeBlock, f.probeAttachEntered
	f.mu.Unlock()
	if blockProbe {
		if entered != nil {
			close(entered)
		}
		<-r.Context().Done()
		return
	}
	if stdout == "" && exitCode == 0 {
		stdout = fmt.Sprintf("OPENSBX_PROBE %s 2222 987654\n", record.Nonce)
	}
	f.mu.Lock()
	probe := f.execRecords[execID]
	probe.ExitCode = exitCode
	f.execRecords[execID] = probe
	f.mu.Unlock()
	writeExecFrames(rw, []byte(stdout), []byte(stderr))
}

func (f *dockerAPIFixture) serveWrappedPayloadAttach(w http.ResponseWriter, r *http.Request, execID string, record dockerExecRecord) {
	conn, rw, ok := f.hijackExecAttach(w, r)
	if !ok {
		return
	}
	defer conn.Close()
	line := f.payloadIdentityLine(record.Nonce, 4321, 987654)
	writeExecFrames(rw, []byte("output\n"), append([]byte(line), []byte("warning\n")...))
	f.mu.Lock()
	process := f.execRecords[execID]
	process.ExitCode = 0
	f.execRecords[execID] = process
	f.guestProcesses[4321] = fakeGuestProcess{Start: 987654, Running: false}
	f.mu.Unlock()
}

func (f *dockerAPIFixture) payloadIdentityLine(nonce string, pid int, start uint64) string {
	f.mu.Lock()
	override := f.payloadPreamble
	f.mu.Unlock()
	if override != "" {
		return override
	}
	return fmt.Sprintf("OPENSBX_EXEC %s %d %d\n", nonce, pid, start)
}

func fakeGuestIdentity(trace *execStartupFixture) (int, uint64) {
	pid, start := trace.guestPID, trace.guestStart
	if pid == 0 {
		pid = 4321
	}
	if start == 0 {
		start = 987654
	}
	return pid, start
}

func setFakeGuestIdentity(rc *runningCommand, pid int, start uint64, err error) {
	rc.identityReady = make(chan struct{})
	rc.guestPID, rc.guestStart, rc.identityErr = pid, start, err
	close(rc.identityReady)
}

func (f *dockerAPIFixture) serveIdentitySignalAttach(w http.ResponseWriter, r *http.Request, execID string, record dockerExecRecord, trace *execStartupFixture) {
	conn, rw, ok := f.hijackExecAttach(w, r)
	if !ok {
		return
	}
	defer conn.Close()
	if len(record.Cmd) != 7 {
		f.t.Errorf("identity signal helper argv shape = %#v", record.Cmd)
		return
	}
	pid, pidErr := strconv.Atoi(record.Cmd[4])
	start, startErr := strconv.ParseUint(record.Cmd[5], 10, 64)
	signal, signalErr := strconv.Atoi(record.Cmd[6])
	f.mu.Lock()
	traceExit := 0
	if trace != nil {
		traceExit = trace.signalExecExitCode
	}
	noAck := f.signalNoAck
	stdoutOverride, stderrOverride := f.signalHelperStdout, f.signalHelperStderr
	process := f.guestProcesses[pid]
	traceGuestPID, traceGuestStart := 0, uint64(0)
	if trace != nil {
		traceGuestPID, traceGuestStart = fakeGuestIdentity(trace)
	}
	if trace != nil && trace.payloadRunning && traceGuestPID == pid {
		process = fakeGuestProcess{Start: traceGuestStart, Running: true}
	}
	valid := pidErr == nil && startErr == nil && signalErr == nil && process.Running && process.Start == start && traceExit == 0
	if valid {
		f.guestProcesses[pid] = fakeGuestProcess{Start: start, Running: false}
		f.signalTargets = append(f.signalTargets, pid)
		if trace != nil && traceGuestPID == pid {
			trace.payloadRunning = false
			trace.payloadExitCode = 143
			trace.payloadPID = 0
		}
	}
	result := f.execRecords[execID]
	result.ExitCode = traceExit
	if !valid && result.ExitCode == 0 {
		result.ExitCode = 124
	}
	f.execRecords[execID] = result
	f.mu.Unlock()
	if valid && trace != nil {
		trace.finishOnce.Do(func() { close(trace.finishPayload) })
	}
	stdout := []byte(nil)
	if valid && !noAck {
		if stdoutOverride != "" {
			stdout = []byte(stdoutOverride)
		} else {
			stdout = []byte(fmt.Sprintf("OPENSBX_SIGNAL %d %d %d\n", pid, start, signal))
		}
	}
	writeExecFrames(rw, stdout, []byte(stderrOverride))
}

func startFakePayloadExec(t *testing.T, trace *execStartupFixture) (*Client, *dockerAPIFixture, runtimeio.CommandDetail) {
	return startFakeCommandExec(t, trace, runtimeio.ExecCommandRequest{Command: "sleep", Args: []string{"3600"}})
}

func startFakeCommandExec(t *testing.T, trace *execStartupFixture, request runtimeio.ExecCommandRequest) (*Client, *dockerAPIFixture, runtimeio.CommandDetail) {
	return startFakeCommandExecWithImageEnv(t, trace, request, nil)
}

func startFakeCommandExecWithImageEnv(t *testing.T, trace *execStartupFixture, request runtimeio.ExecCommandRequest, imageEnv []string) (*Client, *dockerAPIFixture, runtimeio.CommandDetail) {
	t.Helper()
	if trace.payloadStartEntered == nil {
		trace.payloadStartEntered = make(chan struct{})
	}
	if trace.releasePayloadStart == nil {
		trace.releasePayloadStart = make(chan struct{})
	}
	if trace.payloadStarted == nil {
		trace.payloadStarted = make(chan struct{})
	}
	if trace.payloadStartFailed == nil {
		trace.payloadStartFailed = make(chan struct{})
	}
	if trace.finishPayload == nil {
		trace.finishPayload = make(chan struct{})
	}
	dc, fixture := newDockerFixture(t)
	fixture.mu.Lock()
	fixture.execStartup = trace
	fixture.containerEnv = append([]string(nil), imageEnv...)
	fixture.mu.Unlock()
	if err := dc.repo.Save(database.Sandbox{ID: "container-1", Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		trace.releaseStart()
		trace.releaseRunning()
		trace.releasePID()
		trace.releaseSignal()
		trace.releaseIdentityPreamble()
		fixture.mu.Lock()
		trace.payloadRunning = false
		if trace.payloadExitCode == 0 {
			trace.payloadExitCode = 143
		}
		fixture.mu.Unlock()
		trace.finishOnce.Do(func() { close(trace.finishPayload) })
	})
	command, err := dc.ExecCommand(context.Background(), "container-1", request)
	if err != nil {
		t.Fatalf("create fake payload exec: %v", err)
	}
	return dc, fixture, command
}

func waitForFakeExecAttached(t *testing.T, dc *Client, commandID string) *runningCommand {
	t.Helper()
	value, ok := dc.commands.Load(commandID)
	if !ok {
		t.Fatalf("payload command %s is not tracked", commandID)
	}
	rc := value.(*runningCommand)
	select {
	case <-rc.attached:
		rc.mu.Lock()
		startErr := rc.startErr
		rc.mu.Unlock()
		if startErr != nil {
			t.Fatalf("payload Attach failed before readiness check: %v", startErr)
		}
		return rc
	case <-rc.done:
		rc.mu.Lock()
		startErr := rc.startErr
		rc.mu.Unlock()
		t.Fatalf("payload exec finished before Attach: %v", startErr)
	case <-time.After(2 * time.Second):
		t.Fatalf("payload command %s did not complete Attach handshake", commandID)
	}
	return nil
}

func inspectFakePayloadRunning(t *testing.T, dc *Client) bool {
	t.Helper()
	return inspectFakePayload(t, dc).Running
}

func inspectFakePayload(t *testing.T, dc *Client) moby.ExecInspectResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	inspect, err := dc.cli.ExecInspect(ctx, "exec-payload", moby.ExecInspectOptions{})
	if err != nil {
		t.Fatalf("inspect fake payload exec: %v", err)
	}
	return inspect
}
