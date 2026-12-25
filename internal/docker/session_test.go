package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func TestRelayUsesPrivateDuplexExec(t *testing.T) {
	for _, fail := range []string{"POST /containers/container-1/exec", "POST /exec/exec-1/start", ""} {
		c, f := newDockerFixture(t)
		if fail != "" {
			f.fail[fail] = 500
		}
		var out, stderr bytes.Buffer
		s := sandbox.Session{Input: io.NopCloser(strings.NewReader("frame\x00")), Out: &out, Err: &stderr}
		_, err := c.relay(t.Context(), f.containerID, sandbox.ProcessRequest{Command: "cat"}, s)
		if fail != "" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "output\n", out.String())
		require.Equal(t, "warning\n", stderr.String())
		f.mu.Lock()
		defer f.mu.Unlock()
		require.Equal(t, "frame\x00", string(f.stdin))
		require.NotContains(t, f.requests, "GET /exec/exec-1/json")
	}
}

func TestSessionStreamsAndWaitsForExit(t *testing.T) {
	c, f := newOwnedFixture(t)
	var inspections atomic.Int32
	f.handlers["GET /exec/exec-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"ID":"exec-1","ContainerID":"container-1","Running":%t,"ExitCode":17}`, inspections.Add(1) == 1)
	}
	var stdout, stderr bytes.Buffer
	req := sandbox.ProcessRequest{Command: "cat", Args: []string{"-"}, Cwd: "/app", Env: map[string]string{"Z": "a=b", "A": "x"}}
	exit, err := c.Session(t.Context(), f.containerID, req, sandbox.Session{
		Input: io.NopCloser(strings.NewReader("input\n")), Out: &stdout, Err: &stderr,
	})
	require.NoError(t, err)
	require.Equal(t, 17, exit)
	require.Equal(t, int32(2), inspections.Load())
	require.Equal(t, "output\n", stdout.String())
	require.Equal(t, "warning\n", stderr.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, "input\n", string(f.stdin))
	require.Len(t, f.execCreates, 1)
	require.Equal(t, []string{"cat", "-"}, f.execCreates[0].Cmd)
	require.Equal(t, []string{"A=x", "Z=a=b"}, f.execCreates[0].Env)
	require.Equal(t, "/app", f.execCreates[0].WorkingDir)
}

func TestSessionTTYResizesAndDrainsAfterEOF(t *testing.T) {
	c, f := newOwnedFixture(t)
	resized := make(chan struct{})
	resize := make(chan sandbox.Window, 1)
	resize <- sandbox.Window{Width: 100, Height: 32}
	close(resize)
	f.handlers["POST /exec/exec-1/resize"] = func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "100", r.URL.Query().Get("w"))
		assert.Equal(t, "32", r.URL.Query().Get("h"))
		w.WriteHeader(http.StatusOK)
		close(resized)
	}
	f.handlers["POST /exec/exec-1/start"] = func(w http.ResponseWriter, r *http.Request) {
		var start struct {
			Tty         bool
			ConsoleSize []int
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&start))
		assert.True(t, start.Tty)
		assert.Equal(t, []int{24, 80}, start.ConsoleSize)
		conn, rw, ok := f.hijackExecAttach(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		line, err := rw.ReadString(4)
		assert.NoError(t, err)
		assert.Equal(t, "echo hi\n\x04", line)
		select {
		case <-resized:
			_, _ = conn.Write([]byte("hi\r\n"))
		case <-time.After(3 * time.Second):
			t.Error("resize never arrived")
		}
	}
	var stdout, stderr bytes.Buffer
	exit, err := c.Session(t.Context(), f.containerID, sandbox.ProcessRequest{Command: "sh"}, sandbox.Session{
		Input: io.NopCloser(strings.NewReader("echo hi\n")), Out: &stdout, Err: &stderr,
		Window: sandbox.Window{Width: 80, Height: 24}, Resize: resize,
	})
	require.NoError(t, err)
	require.Zero(t, exit)
	require.Equal(t, "hi\r\n", stdout.String())
	require.Empty(t, stderr.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Contains(t, f.execOptions[0], `"Tty":true`)
	require.Contains(t, f.execOptions[0], `"ConsoleSize":[24,80]`)
}

func TestTerminalDeliversEOFWithoutNewlineOrStdin(t *testing.T) {
	for _, text := range []string{"hello", ""} {
		c, f := newOwnedFixture(t)
		session := sandbox.Session{Window: sandbox.Window{Width: 80, Height: 24}, Out: io.Discard}
		want := "\x04"
		if text != "" {
			session.Input = io.NopCloser(strings.NewReader(text))
			want = text + "\x04\x04"
		}
		f.handlers["POST /exec/exec-1/start"] = func(w http.ResponseWriter, r *http.Request) {
			conn, rw, ok := f.hijackExecAttach(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			got := make([]byte, len(want))
			_, err := io.ReadFull(rw, got)
			assert.NoError(t, err)
			assert.Equal(t, want, string(got))
		}
		_, err := c.Session(t.Context(), f.containerID, sandbox.ProcessRequest{Command: "cat"}, session)
		require.NoError(t, err)
		require.Contains(t, f.execOptions[0], `"AttachStdin":true`)
	}
}

func TestSessionInterruptsBlockedIO(t *testing.T) {
	for _, failure := range []string{"cancel", "resize"} {
		t.Run(failure, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			f.fail["POST /exec/exec-1/resize"] = 500
			resize := make(chan sandbox.Window, 1)
			ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			input, writer := io.Pipe()
			defer writer.Close()
			// Keep stdin blocked while the attachment is open.
			f.handlers["POST /exec/exec-1/start"] = func(w http.ResponseWriter, r *http.Request) {
				conn, _, ok := f.hijackExecAttach(w, r)
				if ok {
					defer conn.Close()
					close(entered)
					<-release
				}
			}
			result := make(chan error, 1)
			go func() {
				_, err := c.Session(ctx, f.containerID, sandbox.ProcessRequest{Command: "sh"}, sandbox.Session{
					Window: sandbox.Window{Width: 80, Height: 24}, Resize: resize, Input: input, Out: io.Discard,
				})
				result <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// A long-lived stream must not hold the lifecycle lock.
			unlock, err := c.lifecycle.Lock(ctx, f.containerID)
			require.NoError(t, err)
			unlock()
			cause := errors.New("terminal disconnected")
			if failure == "resize" {
				resize <- sandbox.Window{Width: 120, Height: 30}
				require.ErrorContains(t, <-result, "fixture error")
			} else {
				cancel(cause)
				require.ErrorIs(t, <-result, cause)
			}
			_, err = writer.Write([]byte("late"))
			require.ErrorIs(t, err, io.ErrClosedPipe)
		})
	}
}

func TestSessionRejectsInvalidAttachment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*dockerAPIFixture)
		want  error
	}{
		{"paused", func(f *dockerAPIFixture) { f.paused = true }, sandbox.ErrNotRunning},
		{"foreign", func(f *dockerAPIFixture) { f.containerLabels = nil }, sandbox.ErrNotFound},
		{"missing", func(f *dockerAPIFixture) { f.fail["GET /containers/container-1/json"] = 404 }, sandbox.ErrNotFound},
		{"exec disappeared", func(f *dockerAPIFixture) { f.fail["POST /containers/container-1/exec"] = 404 }, sandbox.ErrNotFound},
		{"owner read", func(f *dockerAPIFixture) { f.failSandboxQuery(2) }, errFixtureQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			tc.setup(f)
			_, err := c.Session(t.Context(), f.containerID, sandbox.ProcessRequest{Command: "sh"}, sandbox.Session{})
			require.ErrorIs(t, err, tc.want)
			require.NotContains(t, f.requests, "POST /exec/exec-1/start")
		})
	}
}

func TestSessionExitFailures(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(*dockerAPIFixture)
	}{
		{"inspect", "fixture error", func(f *dockerAPIFixture) { f.fail["GET /exec/exec-1/json"] = 500 }},
		{"invalid exit", "invalid exit code", func(f *dockerAPIFixture) { f.directExecExitCode = -1 }},
		{"identity", "different exec identity", func(f *dockerAPIFixture) { f.containerID = "another" }},
		{"stream", "unrecognized stream", func(f *dockerAPIFixture) { f.attachBody = string(dockerOutputFrame(9, []byte("bad"))) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			tc.setup(f)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := c.Session(ctx, "container-1", sandbox.ProcessRequest{Command: "true"}, sandbox.Session{Out: io.Discard, Err: io.Discard})
			require.ErrorContains(t, err, tc.want)
		})
	}
}
