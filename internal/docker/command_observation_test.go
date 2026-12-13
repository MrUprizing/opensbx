package docker

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	moby "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestFinishedCommandLogsExpireWithoutInterruptingOpenReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{}
		rc := &runningCommand{
			sandboxID: "owner", stdout: newRingBuffer(32), stderr: newRingBuffer(32),
			done: make(chan struct{}), finished: true, exitCode: 17,
		}
		c.commands.Store("cmd", rc)
		_, err := io.WriteString(rc.stdout, "last line\n")
		require.NoError(t, err)
		c.finishCommand("cmd", rc)
		<-rc.done
		time.Sleep(5*time.Minute - time.Second)
		logs, err := c.GetCommandLogs(t.Context(), "owner", "cmd")
		require.NoError(t, err)
		require.Equal(t, 17, *logs.ExitCode)
		stdout, stderr, err := c.StreamCommandLogs(t.Context(), "owner", "cmd")
		require.NoError(t, err)
		defer stdout.Close()
		defer stderr.Close()

		time.Sleep(time.Second)
		synctest.Wait()
		_, err = c.GetCommandLogs(t.Context(), "owner", "cmd")
		require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
		data, err := io.ReadAll(stdout)
		require.NoError(t, err)
		require.Equal(t, "last line\n", string(data))
		data, err = io.ReadAll(stderr)
		require.NoError(t, err)
		require.Empty(t, data)
	})
}

// The fixture keeps HTTP connections alive; only the upgraded exec stream
// reaches EOF during the call. Cancel at its read or local close boundary.
type cancelStreamConn struct {
	net.Conn
	cancel context.CancelFunc
	atEOF  bool
}

func (c *cancelStreamConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.atEOF && err == io.EOF {
		c.cancel()
	}
	return n, err
}

func (c *cancelStreamConn) Close() error {
	err := c.Conn.Close()
	if !c.atEOF {
		c.cancel()
	}
	return err
}

func TestCancellationAtExecStreamBoundaries(t *testing.T) {
	for _, stage := range []string{"output EOF", "signal helper close"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &cancelStreamConn{Conn: conn, cancel: cancel, atEOF: stage == "output EOF"}, nil
			}
			c, f := newDockerFixtureWithRoundTripper(t, tr)
			if stage == "output EOF" {
				result, err := c.execWithStdin(ctx, f.containerID, []string{"true"}, nil)
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, result)
				require.NotContains(t, f.requests, "GET /exec/exec-1/json")
				return
			}

			f.handlers["GET /exec/payload/json"] = dockerJSON(`{"ID":"payload","Running":true,"Pid":1234}`)
			f.guestProcesses[42] = fakeGuestProcess{Start: 123, Running: true}
			rc := &runningCommand{execID: "payload", sandboxID: f.containerID, attached: make(chan struct{}), done: make(chan struct{}), cancel: func() {}}
			close(rc.attached)
			setFakeGuestIdentity(rc, 42, 123, nil)
			c.commands.Store("cmd", rc)
			_, err := c.KillCommand(ctx, f.containerID, "cmd", 15)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, []int{42}, f.signalTargets)
			require.Contains(t, f.requests, "GET /exec/exec-signal/json")
		})
	}
}

type inspectTransport struct {
	base    http.RoundTripper
	onClose func()
}

func (tr inspectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasPrefix(req.URL.Path, "/v1.53/exec/") && strings.HasSuffix(req.URL.Path, "/json") {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: &inspectBody{Reader: strings.NewReader(`{"ID":"exec-1","ContainerID":"container-1","Running":true,"Pid":0}`), onClose: tr.onClose}}, nil
	}
	return tr.base.RoundTrip(req)
}

type inspectBody struct {
	io.Reader
	onClose func()
}

func (b *inspectBody) Close() error {
	b.onClose()
	return nil
}

func TestExecCancellationAtInspectCompletion(t *testing.T) {
	for _, stage := range []string{"file", "probe", "startup", "session"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			base := http.DefaultTransport.(*http.Transport).Clone()
			base.Proxy = nil
			t.Cleanup(base.CloseIdleConnections)
			c, f := newDockerFixtureWithRoundTripper(t, inspectTransport{base: base, onClose: cancel})
			var err error
			switch stage {
			case "file":
				_, err = c.execWithStdin(ctx, f.containerID, []string{"true"}, nil)
			case "probe":
				_, err = c.probeIdentity(ctx, f.containerID, "nonce", "", nil)
			case "startup":
				rc := &runningCommand{execID: "exec-1", attached: make(chan struct{})}
				close(rc.attached)
				err = c.waitCommandRunning(ctx, rc)
			case "session":
				seedDockerLifecycleOwner(t, c, f.containerID)
				_, err = c.Session(ctx, f.containerID, sandbox.ProcessRequest{Command: "true"}, sandbox.Session{Out: io.Discard, Err: io.Discard})
			}
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestStartupPollReturnsStreamFailureWhileWaitingForPID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inspected := make(chan struct{}, 1)
		tr := inspectTransport{onClose: func() { inspected <- struct{}{} }}
		cli, err := moby.New(moby.WithHost("tcp://127.0.0.1:2375"), moby.WithAPIVersion("1.53"),
			moby.WithHTTPClient(&http.Client{Transport: tr}))
		require.NoError(t, err)
		defer cli.Close()
		c := &Client{cli: cli}
		rc := &runningCommand{execID: "exec-1", attached: make(chan struct{}), done: make(chan struct{})}
		close(rc.attached)
		result := make(chan error, 1)
		go func() { result <- c.waitCommandRunning(t.Context(), rc) }()
		<-inspected
		synctest.Wait()
		rc.mu.Lock()
		rc.streamErr = io.ErrUnexpectedEOF
		close(rc.done)
		rc.mu.Unlock()
		require.ErrorIs(t, <-result, io.ErrUnexpectedEOF)
	})
}

func TestCanceledStartupAtAttachLeavesPayloadAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Neither attachment nor a running exec with PID zero proves readiness.
		tr := inspectTransport{onClose: func() {}}
		cli, err := moby.New(moby.WithHost("tcp://127.0.0.1:2375"), moby.WithAPIVersion("1.53"),
			moby.WithHTTPClient(&http.Client{Transport: tr}))
		require.NoError(t, err)
		defer cli.Close()
		c := &Client{cli: cli}
		payload, stop := context.WithCancel(t.Context())
		defer stop()
		rc := &runningCommand{execID: "exec-1", sandboxID: "owner", attached: make(chan struct{}), done: make(chan struct{}), cancel: stop}
		c.commands.Store("cmd", rc)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := c.KillCommand(ctx, "owner", "cmd", 15)
			result <- err
		}()
		synctest.Wait()
		close(rc.attached)
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		require.NoError(t, payload.Err())
	})
}

func TestCommandRingDrainsAcrossWrapBeforeReportingFailure(t *testing.T) {
	ring := newRingBuffer(6)
	reader := ring.NewReader()
	defer reader.Close()
	n, err := reader.Read(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	_, err = ring.Write([]byte("abcde"))
	require.NoError(t, err)
	prefix := make([]byte, 3)
	_, err = io.ReadFull(reader, prefix)
	require.NoError(t, err)
	require.Equal(t, "abc", string(prefix))
	_, err = ring.Write([]byte("fghi"))
	require.NoError(t, err)
	ring.closeWithError(io.ErrUnexpectedEOF)
	tail, err := io.ReadAll(reader)
	require.Equal(t, "defghi", string(tail))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestIdentityRequiresRestorableEnvironmentAndCompleteRecord(t *testing.T) {
	for _, entry := range []string{"MISSING_EQUALS", "=value", "9NAME=x", "A-B=x", "BASHOPTS=x", "ZSH_VERSION=x"} {
		_, ok := identityEnvironment([]string{entry}, nil)
		require.False(t, ok, entry)
	}
	_, _, err := parseIdentity([]byte("OPENSBX_EXEC nonce 123 456"), "OPENSBX_EXEC", "nonce")
	require.Error(t, err)
}

func TestMissingIdentityFailsWaitAndBothLogInterfaces(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.handlers["POST /exec/exec-1/start"] = func(w http.ResponseWriter, r *http.Request) {
		conn, rw, ok := f.hijackExecAttach(w, r)
		if ok {
			defer conn.Close()
			writeExecFrames(rw, []byte("partial"), []byte("OPENSBX_EXEC"))
		}
	}
	cmd, err := c.ExecCommand(t.Context(), f.containerID, runtimeio.ExecCommandRequest{Command: "true"})
	require.NoError(t, err)
	_, err = c.WaitCommand(t.Context(), f.containerID, cmd.ID)
	require.ErrorContains(t, err, "preamble was not received")
	_, logErr := c.GetCommandLogs(t.Context(), f.containerID, cmd.ID)
	require.ErrorIs(t, logErr, err)
	out, stderr, streamErr := c.StreamCommandLogs(t.Context(), f.containerID, cmd.ID)
	require.NoError(t, streamErr)
	defer out.Close()
	defer stderr.Close()
	data, readErr := io.ReadAll(out)
	require.Equal(t, "partial", string(data))
	require.ErrorIs(t, readErr, err)
	data, readErr = io.ReadAll(stderr)
	require.Empty(t, data)
	require.ErrorIs(t, readErr, err)
}

func TestCommandStreamEOFDoesNotProveProcessExit(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.handlers["GET /exec/exec-1/json"] = dockerJSON(`{"ID":"exec-1","Running":true}`)
	cmd, err := c.ExecCommand(t.Context(), f.containerID, runtimeio.ExecCommandRequest{Command: "sleep", Args: []string{"1"}})
	require.NoError(t, err)
	_, err = c.WaitCommand(t.Context(), f.containerID, cmd.ID)
	require.ErrorContains(t, err, "without confirmed termination")
	record, err := c.repo.FindCommandByID(cmd.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Nil(t, record.ExitCode)
	require.Nil(t, record.FinishedAt)
}

func TestWaitGuestIdentityRejectsUnusableObservations(t *testing.T) {
	c := &Client{}
	_, _, err := c.waitGuestIdentity(t.Context(), &runningCommand{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	done := make(chan struct{})
	close(done)
	rc := &runningCommand{done: done, identityReady: make(chan struct{}), finished: true}
	_, _, err = c.waitGuestIdentity(t.Context(), rc)
	require.ErrorIs(t, err, sandbox.ErrCommandFinished)
	for _, tc := range []struct {
		name                   string
		identityErr, streamErr error
	}{
		{"identity", sandbox.ErrUnsupported, nil},
		{"stream", nil, io.ErrUnexpectedEOF},
		{"invalid PID", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := &runningCommand{streamErr: tc.streamErr, identityReady: make(chan struct{})}
			rc.publishIdentity(1, 42, tc.identityErr)
			pid, start, err := c.waitGuestIdentity(t.Context(), rc)
			require.Zero(t, pid)
			require.Zero(t, start)
			switch {
			case tc.identityErr != nil:
				require.ErrorIs(t, err, tc.identityErr)
			case tc.streamErr != nil:
				require.ErrorIs(t, err, tc.streamErr)
			default:
				require.ErrorContains(t, err, "not ready")
			}
		})
	}
}

func TestWaitersRecheckTerminalStateOnWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{}
		rc := &runningCommand{done: make(chan struct{}), identityReady: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		require.NoError(t, ctx.Err())
		result := make(chan error, 1)
		go func() {
			_, _, err := c.waitGuestIdentity(ctx, rc)
			result <- err
		}()
		synctest.Wait()
		// Cancellation while consuming a valid notification wins over readiness.
		rc.mu.Lock()
		rc.guestPID, rc.guestStart = 42, 123
		close(rc.identityReady)
		cancel()
		rc.mu.Unlock()
		require.ErrorIs(t, <-result, context.Canceled)
		require.ErrorIs(t, c.waitCommandRunning(ctx, rc), context.Canceled)
		go func() { result <- c.waitCommandRunning(t.Context(), rc) }()
		synctest.Wait()
		rc.mu.Lock()
		rc.startErr = io.ErrUnexpectedEOF
		close(rc.done)
		rc.mu.Unlock()
		require.ErrorIs(t, <-result, io.ErrUnexpectedEOF)
	})
}

func TestCommandEndsDuringStartupInspection(t *testing.T) {
	for _, scenario := range []string{"finished", "done"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newDockerFixture(t)
			rc := &runningCommand{execID: "exec-1", attached: make(chan struct{}), done: make(chan struct{})}
			close(rc.attached)
			f.handlers["GET /exec/exec-1/json"] = func(w http.ResponseWriter, r *http.Request) {
				rc.mu.Lock()
				rc.finished = scenario == "finished"
				close(rc.done)
				rc.mu.Unlock()
				dockerJSON(`{"ID":"exec-1","Running":false}`)(w, r)
			}
			require.ErrorIs(t, c.waitCommandRunning(t.Context(), rc), sandbox.ErrCommandFinished)
			require.Equal(t, []string{"GET /exec/exec-1/json"}, f.requests)
		})
	}
}

type canceledInput struct{ cancel context.CancelFunc }

func (r canceledInput) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.ErrClosedPipe
}

func TestSynchronousExecRequiresConfirmedCompletion(t *testing.T) {
	c, f := newDockerFixture(t)
	f.handlers["GET /exec/exec-1/json"] = dockerJSON(`{"ID":"exec-1","Running":true}`)
	_, err := c.execWithStdin(t.Context(), f.containerID, []string{"cat"}, strings.NewReader("hello"))
	require.ErrorContains(t, err, "before confirmed completion")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = c.execWithStdin(ctx, f.containerID, []string{"cat"}, canceledInput{cancel})
	require.ErrorIs(t, err, context.Canceled)
}
