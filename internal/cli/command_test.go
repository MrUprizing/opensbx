package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestMachineReadableCommandOutput(t *testing.T) {
	useCLI(t, serveCLIResponse)
	for _, tc := range []struct{ args, want string }{
		{"ls -q", "sbx-123\n"},
		{"exec -dq demo -- node", "cmd-1\n"},
		{"logs --json demo cmd-1", `{"stdout":"hello\n","stderr":""}` + "\n"},
	} {
		var out, stderr bytes.Buffer
		require.NoError(t, Run(t.Context(), strings.Fields(tc.args), nil, &out, &stderr))
		require.Equal(t, tc.want, out.String())
		require.Empty(t, stderr.String())
	}
}

func TestCommandListPagination(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" {
			serveCLIResponse(w, r)
			return
		}
		assert.Equal(t, "GET /v1/sandboxes/sbx-123/cmd?cursor=a%2Bb%26c&limit=12", r.Method+" "+r.RequestURI)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"commands":[],"next_cursor":"continue"}`)
	})
	var out bytes.Buffer
	err := Run(t.Context(), []string{"command", "list", "demo", "--limit", "12", "--cursor", "a+b&c", "--json"}, nil, &out, io.Discard)
	require.NoError(t, err)
	require.JSONEq(t, `{"commands":[],"next_cursor":"continue"}`, out.String())
	for _, flag := range []string{"--limit=0", "--limit=201", "--limit=-1", "--limit=bad", "--limit=", "--cursor="} {
		err := Run(t.Context(), []string{"command", "list", "demo", flag}, nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, strings.Split(flag, "=")[0])
	}
}

func TestOperationGuards(t *testing.T) {
	for _, program := range [][]string{nil, {"", "arg"}} {
		err := runOperation(t.Context(), commandSpec{group: "command", name: "exec"}, []string{"demo"}, program, &options{addr: "invalid"}, nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, "exec requires -- PROGRAM")
	}
	err := snapshot(t.Context(), nil, "unknown", nil, &options{}, io.Discard)
	require.ErrorContains(t, err, "unknown snapshot operation")
	require.ErrorContains(t, guestExit(models.CommandDetail{}), "no confirmed exit code")
	for _, code := range []int{-1, 256} {
		require.ErrorContains(t, guestExit(models.CommandDetail{ExitCode: &code}), "unsupported exit code")
	}
}

func TestRunJSONRequiresTextAndPreservesGuestExit(t *testing.T) {
	for _, tc := range []struct{ name, stderr string }{{"text", "warning"}, {"binary", "\xff"}} {
		t.Run(tc.name, func(t *testing.T) {
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "POST /v1/runs", r.Method+" "+r.RequestURI)
				w.Header().Set("Content-Type", "application/x-ndjson")
				enc := json.NewEncoder(w)
				assert.NoError(t, enc.Encode(models.RunEvent{Type: "stdout", Data: []byte("ok\n")}))
				assert.NoError(t, enc.Encode(models.RunEvent{Type: "stderr", Data: []byte(tc.stderr)}))
				assert.NoError(t, enc.Encode(models.RunEvent{Type: "exit", ExitCode: new(23)}))
			})
			var out, stderr bytes.Buffer
			err := Run(t.Context(), []string{"run", "local", "--json", "--", "sh"}, nil, &out, &stderr)
			require.Empty(t, stderr.String())
			if tc.name == "binary" {
				require.ErrorContains(t, err, "not UTF-8")
				require.Empty(t, out.String())
				return
			}
			require.EqualError(t, err, "exit status 23")
			require.JSONEq(t, `{"exit_code":23,"stdout":"ok\n","stderr":"warning"}`, out.String())
		})
	}
}

func TestInteractiveExecStreamsRedirectedInputUntilEOF(t *testing.T) {
	const payload = "abc\x00def"
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" {
			serveCLIResponse(w, r)
			return
		}
		assert.Equal(t, "/v1/sandboxes/sbx-123/terminal", r.URL.Path)
		conn, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		kind, data, err := conn.Read(ctx)
		if !assert.NoError(t, err) {
			return
		}
		assert.Equal(t, websocket.MessageText, kind)
		assert.JSONEq(t, `{"type":"start","interactive":true,"exec":{"command":"cat","args":[],"cwd":"/work","env":{"A":"1"}}}`, string(data))
		var input bytes.Buffer
		for {
			kind, data, err = conn.Read(ctx)
			if !assert.NoError(t, err) {
				return
			}
			if kind == websocket.MessageText {
				assert.JSONEq(t, `{"type":"eof"}`, string(data))
				break
			}
			input.Write(data)
		}
		assert.Equal(t, payload, input.String())
		assert.NoError(t, conn.Write(ctx, websocket.MessageBinary, append([]byte{1}, input.Bytes()...)))
		assert.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","exit_code":7}`)))
	})
	run := func(t *testing.T, in *os.File) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var out bytes.Buffer
		err := Run(ctx, []string{"exec", "-i", "demo", "--cwd", "/work", "-e", "A=1", "--", "cat"}, in, &out, io.Discard)
		require.Equal(t, &ExitError{Code: 7}, err)
		require.Equal(t, payload, out.String())
	}
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "stdin")
		require.NoError(t, os.WriteFile(path, []byte(payload), 0600))
		in, err := os.Open(path)
		require.NoError(t, err)
		defer in.Close()
		run(t, in)
	})
	t.Run("pipe", func(t *testing.T) {
		in, w, err := os.Pipe()
		require.NoError(t, err)
		defer in.Close()
		_, err = io.WriteString(w, payload)
		require.NoError(t, w.Close())
		require.NoError(t, err)
		run(t, in)
	})
}

func TestExecInterruptBeforeAndAfterIdentity(t *testing.T) {
	for _, beforeID := range []bool{true, false} {
		name, want := "unconfirmed signal", "SIGINT was not confirmed"
		if beforeID {
			name, want = "unknown outcome", "before receiving a command ID"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/sandboxes/resolve":
					serveCLIResponse(w, r)
				case r.URL.Path == "/v1/sandboxes/sbx-123/cmd":
					if !beforeID {
						serveCLIResponse(w, r)
						return
					}
					cancel()
					w.WriteHeader(http.StatusRequestTimeout)
				case r.URL.Path == "/v1/sandboxes/sbx-123/cmd/cmd-1/kill":
					assert.False(t, beforeID)
					assert.Equal(t, "POST", r.Method)
					w.WriteHeader(http.StatusConflict)
				case r.Method == "GET":
					cancel()
					w.WriteHeader(http.StatusRequestTimeout)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
			})
			var out, stderr bytes.Buffer
			err := Run(ctx, []string{"exec", "demo", "--", "node"}, nil, &out, &stderr)
			require.Equal(t, &ExitError{Code: 130}, err)
			require.Empty(t, out.String())
			require.Contains(t, stderr.String(), want)
		})
	}
}

func TestForegroundIncompleteObservationDoesNotPublishJSON(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"lost status", "wait stream ended without a confirmed exit code"},
		{"stalled logs", "log stream did not close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Query().Has("wait") && tc.name == "lost status":
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.WriteHeader(http.StatusOK)
				case r.URL.Query().Has("stream") && tc.name == "stalled logs":
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
				default:
					serveCLIResponse(w, r)
				}
			})
			var out bytes.Buffer
			err := Run(ctx, []string{"exec", "--json", "demo", "--", "sh"}, nil, &out, io.Discard)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out.String())
		})
	}
}
