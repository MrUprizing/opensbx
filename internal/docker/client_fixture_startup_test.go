package docker

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
)

func (f *dockerAPIFixture) serveStartupPayload(w http.ResponseWriter, r *http.Request, trace *execStartupFixture, record dockerExecRecord) {
	_, _ = io.Copy(io.Discard, r.Body)
	trace.startEnteredOnce.Do(func() { close(trace.payloadStartEntered) })
	select {
	case <-trace.releasePayloadStart:
	case <-r.Context().Done():
		return
	}
	f.mu.Lock()
	startFailure := trace.payloadStartFailure
	if startFailure {
		f.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"fixture payload exec start failed"}`))
		trace.startFailedOnce.Do(func() { close(trace.payloadStartFailed) })
		return
	}
	trace.payloadRunning = true
	if trace.payloadWaitForRunningRelease || trace.payloadFinishOnStart {
		trace.payloadRunning = false
	}
	if trace.payloadRunning {
		trace.payloadPID = 4321
		guestPID, guestStart := fakeGuestIdentity(trace)
		f.guestProcesses[guestPID] = fakeGuestProcess{Start: guestStart, Running: true}
	}
	trace.payloadWasStarted = true
	if trace.payloadFinishOnStart {
		trace.payloadExitCode = 0
	}
	finishOnStart := trace.payloadFinishOnStart
	f.mu.Unlock()
	trace.startedOnce.Do(func() { close(trace.payloadStarted) })
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		f.t.Error("Docker fixture response writer does not support hijacking")
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		f.t.Errorf("hijack payload exec start response: %v", err)
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	_ = rw.Flush()
	if trace.blockPayloadIdentity {
		if trace.identityEntered != nil {
			trace.identityEnteredOnce.Do(func() { close(trace.identityEntered) })
		}
		select {
		case <-trace.releaseIdentity:
		case <-r.Context().Done():
			return
		}
	}
	f.writePayloadIdentity(rw, trace, record)
	if finishOnStart {
		return
	}
	if trace.payloadWaitForRunningRelease {
		select {
		case <-trace.releasePayloadRunning:
			f.mu.Lock()
			trace.payloadRunning = true
			if trace.payloadWaitForPIDRelease {
				trace.payloadPID = 0
			} else {
				trace.payloadPID = 4321
				guestPID, guestStart := fakeGuestIdentity(trace)
				f.guestProcesses[guestPID] = fakeGuestProcess{Start: guestStart, Running: true}
			}
			f.mu.Unlock()
			if trace.payloadRunningReady != nil {
				close(trace.payloadRunningReady)
			}
			if trace.payloadWaitForPIDRelease {
				select {
				case <-trace.releasePayloadPID:
					f.mu.Lock()
					trace.payloadPID = 4321
					guestPID, guestStart := fakeGuestIdentity(trace)
					f.guestProcesses[guestPID] = fakeGuestProcess{Start: guestStart, Running: true}
					f.mu.Unlock()
					if trace.payloadPIDReady != nil {
						close(trace.payloadPIDReady)
					}
				case <-trace.finishPayload:
					return
				case <-r.Context().Done():
					return
				}
			}
		case <-trace.finishPayload:
			return
		case <-r.Context().Done():
			return
		}
	}
	select {
	case <-trace.finishPayload:
	case <-r.Context().Done():
		return
	}
}

func (f *dockerAPIFixture) writePayloadIdentity(rw *bufio.ReadWriter, trace *execStartupFixture, record dockerExecRecord) {
	chunks := trace.payloadPreambleChunks
	if chunks == nil {
		line := trace.payloadPreamble
		if line == "" {
			pid, start := fakeGuestIdentity(trace)
			line = f.payloadIdentityLine(record.Nonce, pid, start)
		}
		chunks = [][]byte{[]byte(line)}
	}
	for i, part := range chunks {
		part = bytes.ReplaceAll(part, []byte("{{NONCE}}"), []byte(record.Nonce))
		if i == len(chunks)-1 && len(trace.payloadStderrTail) > 0 {
			tail := bytes.ReplaceAll(trace.payloadStderrTail, []byte("{{NONCE}}"), []byte(record.Nonce))
			part = append(append([]byte(nil), part...), tail...)
		}
		writeExecFrames(rw, nil, part)
	}
}

func (f *dockerAPIFixture) serveBlockedSignalAttach(w http.ResponseWriter, r *http.Request, trace *execStartupFixture, _ dockerExecRecord) {
	_, _ = io.Copy(io.Discard, r.Body)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		f.t.Error("Docker fixture response writer does not support hijacking")
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		f.t.Errorf("hijack signal exec start response: %v", err)
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	_ = rw.Flush()
	trace.signalAttachOnce.Do(func() { close(trace.signalAttachEntered) })
	select {
	case <-trace.releaseSignalAttach:
	case <-r.Context().Done():
		return
	}
	writeExecFrames(rw, []byte("signal\n"), nil)
}

func (f *dockerAPIFixture) serveExecInspect(w http.ResponseWriter, execID string) {
	f.mu.Lock()
	trace := f.execStartup
	record, ok := f.execRecords[execID]
	if !ok && trace != nil {
		switch execID {
		case "exec-payload":
			record, ok = dockerExecRecord{Kind: "payload"}, true
		case "exec-signal":
			record, ok = dockerExecRecord{Kind: "signal", ExitCode: trace.signalExecExitCode}, true
		}
	}
	if !ok {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"exec not found"}`))
		return
	}
	switch record.Kind {
	case "probe", "signal":
		exitCode := record.ExitCode
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"ID":%q,"Running":false,"ExitCode":%d}`, execID, exitCode)
	case "direct":
		exitCode := f.directExecExitCode
		if f.directExecInspectCount < len(f.directExecExitCodes) {
			exitCode = f.directExecExitCodes[f.directExecInspectCount]
		}
		f.directExecInspectCount++
		containerID := f.containerID
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"ID":%q,"ContainerID":%q,"Running":false,"ExitCode":%d}`, execID, containerID, exitCode)
	case "payload":
		containerID := f.containerID
		if trace == nil {
			f.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ID":%q,"ContainerID":%q,"Running":false,"ExitCode":0}`, execID, containerID)
			return
		}
		running, started, pid, exitCode := trace.payloadRunning, trace.payloadWasStarted, trace.payloadPID, trace.payloadExitCode
		trace.payloadInspectCalls++
		f.mu.Unlock()
		if !started || running {
			_, _ = fmt.Fprintf(w, `{"ID":%q,"ContainerID":%q,"Running":%t,"Pid":%d,"ExitCode":null}`, execID, containerID, running, pid)
		} else {
			_, _ = fmt.Fprintf(w, `{"ID":%q,"ContainerID":%q,"Running":false,"Pid":%d,"ExitCode":%d}`, execID, containerID, pid, exitCode)
		}
	default:
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"exec not found"}`))
	}
}

func (r *execStartupFixture) releaseStart() {
	r.releaseStartOnce.Do(func() { close(r.releasePayloadStart) })
}

func (r *execStartupFixture) releaseRunning() {
	if r.releasePayloadRunning != nil {
		r.runningReleaseOnce.Do(func() { close(r.releasePayloadRunning) })
	}
}

func (r *execStartupFixture) releasePID() {
	if r.releasePayloadPID != nil {
		r.pidReleaseOnce.Do(func() { close(r.releasePayloadPID) })
	}
}

func (r *execStartupFixture) releaseSignal() {
	if r.releaseSignalAttach != nil {
		r.releaseSignalOnce.Do(func() { close(r.releaseSignalAttach) })
	}
}

func (r *execStartupFixture) releaseIdentityPreamble() {
	if r.releaseIdentity != nil {
		r.releaseIdentityOnce.Do(func() { close(r.releaseIdentity) })
	}
}
