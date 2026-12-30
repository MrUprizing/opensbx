//go:build darwin || linux

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
	"opensbx/models"
)

func TestTTYResourceTables(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/sandboxes/sbx-123/stats":
			_, _ = io.WriteString(w, `{"cpu_percent":12.34,"memory":{"usage":1024,"limit":4096,"percent":25},"pids":5}`)
		case "/v1/sandboxes/sbx-123/cmd":
			if r.URL.Query().Get("limit") == "1" {
				_, _ = io.WriteString(w, `{"commands":[{"id":"a","name":"node"}],"next_cursor":"v1.abc"}`)
				return
			}
			_, _ = io.WriteString(w, `{"commands":[{"id":"a","name":"node"},{"id":"b","name":"test","exit_code":7},{"id":"c","name":"sh","finished_at":10},{"id":"d","name":"sleep","unobserved":true}]}`)
		case "/v1/snapshots":
			_, _ = io.WriteString(w, `[{"id":"snap","name":"base","sandbox_id":"sbx-123","runtime":"docker","size":2048}]`)
		case "/v1/volumes":
			_, _ = io.WriteString(w, `[{"id":"vol-1","name":"cache","runtime":"docker","size_mib":5120,"capacity_mib":5120,"attachments":["sbx-1"]},{"id":"vol-2","name":"other","runtime":"docker"}]`)
		default:
			serveCLIResponse(w, r)
		}
	})
	t.Setenv("NO_COLOR", "1")
	for args, want := range map[string][]string{
		"sandbox stats demo":          {"CPU MEMORY / LIMIT MEMORY PIDS", "12.3% 1.0 KiB / 4.0 KiB 25.0% 5"},
		"command list demo":           {"ID PROGRAM STATUS STARTED CWD", "a node running", "b test exit 7", "c sh unknown", "d sleep unknown"},
		"command list demo --limit 1": {"a node running", "Next page: --cursor v1.abc"},
		"snapshot ls":                 {"ID NAME SANDBOX RUNTIME SIZE CREATED", "snap base sbx-123 docker 2.0 KiB"},
		"volume ls":                   {"ID NAME RUNTIME QUOTA CAPACITY ATTACHED CREATED", "vol-1 cache docker 5120 MiB 5120 MiB 1", "vol-2 other docker none unknown 0"},
	} {
		t.Run(args, func(t *testing.T) {
			text := captureTTY(t, func(slave *os.File) {
				require.NoError(t, Run(t.Context(), strings.Fields(args), nil, slave, io.Discard))
			})
			for _, field := range want {
				require.Contains(t, strings.Join(strings.Fields(text), " "), field)
			}
		})
	}
}

func TestTTYReadAndStatsFailures(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" {
			serveCLIResponse(w, r)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err = readText(slave, "")
	require.ErrorContains(t, err, "redirected UTF-8 stdin")
	err = Run(t.Context(), []string{"sandbox", "stats", "demo"}, nil, slave, io.Discard)
	require.ErrorContains(t, err, "HTTP 503")
}

// A sentinel lets us read the complete terminal output without relying on
// platform-specific behavior when the slave closes.
func captureTTY(t *testing.T, run func(*os.File)) string {
	t.Helper()
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	done := make(chan string, 1)
	go func() {
		r := bufio.NewReader(master)
		var b strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil || strings.TrimSpace(line) == "END" {
				done <- b.String()
				return
			}
			b.WriteString(line)
		}
	}()
	run(slave)
	_, err = io.WriteString(slave, "END\n")
	require.NoError(t, err)
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading terminal output")
		return ""
	}
}

func TestTTYTransferProgressStaysOnStderr(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	require.NoError(t, os.WriteFile(src, []byte("test"), 0600))
	archive := transferArchive(t, "tool", []byte("test"))
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" {
			serveCLIResponse(w, r)
			return
		}
		assert.Equal(t, transferPath, r.URL.Path)
		if r.Method == "PUT" {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		sendArchive(w, archive, "complete")
	})
	var out bytes.Buffer
	text := captureTTY(t, func(slave *os.File) {
		require.NoError(t, Run(t.Context(), []string{"file", "push", "demo", src, "/tool"}, nil, &out, slave))
		require.NoError(t, Run(t.Context(), []string{"file", "pull", "demo", "/tool", dst}, nil, &out, slave))
	})
	require.Contains(t, text, "Uploading 4 bytes")
	require.Contains(t, text, fmt.Sprintf("Downloading %d bytes", len(archive)))
	require.Equal(t, "push /tool complete\npull "+dst+" complete\n", out.String())
}

func TestRunTTYDimensionsAndPipeFallback(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	require.NoError(t, pty.Setsize(slave, &pty.Winsize{Rows: 34, Cols: 120}))
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	for _, tc := range []struct {
		in            *os.File
		flags         string
		width, height uint16
	}{{slave, "-t", 120, 34}, {r, "-it", 80, 24}} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		useCLI(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/runs/terminal", r.URL.Path)
			conn, err := websocket.Accept(w, r, nil)
			if !assert.NoError(t, err) {
				return
			}
			defer conn.CloseNow()
			_, data, err := conn.Read(ctx)
			if !assert.NoError(t, err) {
				return
			}
			var req models.TerminalRequest
			assert.NoError(t, json.Unmarshal(data, &req))
			assert.Equal(t, tc.width, req.Width)
			assert.Equal(t, tc.height, req.Height)
			assert.Equal(t, tc.flags == "-it", req.Interactive)
			if assert.NotNil(t, req.Sandbox) {
				assert.Equal(t, []models.Mount{{Volume: "cache", Version: "stable", Destination: "/data", ReadOnly: true}}, req.Sandbox.Mounts)
			}
			assert.Equal(t, []string{"--mount", "guest"}, req.Exec.Args)
			assert.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","exit_code":0}`)))
		})
		require.NoError(t, Run(ctx, []string{"run", tc.flags, "local", "--mount", "cache@stable:/data:ro", "--", "sh", "--mount", "guest"}, tc.in, io.Discard, io.Discard))
	}
}

func TestTTYListAndRestorationOnHandshakeFailure(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	t.Setenv("NO_COLOR", "1")
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Query().Get("display") != "true" {
			t.Error("expected display metadata")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-1","name":"demo\u001b[2J","image":"sha256:123","image_ref":"node:22","status":"running"}]}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, Run(ctx, []string{"ls", "--addr", addr}, slave, slave, io.Discard))
	text := make(chan string, 1)
	go func() {
		r := bufio.NewReader(master)
		header, _ := r.ReadString('\n')
		row, _ := r.ReadString('\n')
		text <- header + row
	}()
	select {
	case got := <-text:
		require.Contains(t, got, "EXPIRES")
		require.Contains(t, got, "node:22")
		require.NotContains(t, got, "\x1b")
		require.False(t, strings.Contains(got, "\t"))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fd := int(slave.Fd())
	before, err := term.GetState(fd)
	require.NoError(t, err)
	err = Run(ctx, []string{"run", "--addr", addr, "-it", "local", "--", "sh"}, slave, slave, io.Discard)
	require.Error(t, err)
	after, err := term.GetState(fd)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
