package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"opensbx/models"

	"github.com/stretchr/testify/require"
)

func TestCLIRejectsInvalidCombinationsOffline(t *testing.T) {
	t.Setenv("ADDR", "invalid")
	for _, tc := range []struct{ args, want string }{
		{"logs demo cmd --json --follow", "incompatible"},
		{"exec demo -q -- node", "requires --detach"},
		{"command kill demo cmd --signal 65", "--signal"},
		{"doctor -q", "--quiet"},
		{"warm ls -q", "--quiet"},
		{"template init -q", "--quiet"},
		{"template validate missing -q", "--quiet"},
		{"start --json", "management option"},
		{"stop", "only through the opensbx binary"},
		{"health", "--addr"},
		{"warm ls", "--addr"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var out bytes.Buffer
			err := Run(t.Context(), strings.Fields(tc.args), nil, &out, io.Discard)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out.String())
		})
	}
}

func TestManagementFailuresDoNotPrintSuccess(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0600))
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" && r.Method == "GET" {
			serveCLIResponse(w, r)
			return
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	})
	for _, args := range []string{
		"health", "snapshot create demo", "snapshot ls", "snapshot restore snap --yes", "snapshot tree", "snapshot prune --dry-run",
		"sandbox ensure demo --image node", "sandbox tags demo", "sandbox tags demo --clear",
		"command list demo", "command wait demo cmd", "command inspect demo cmd",
		"exec demo -- sh", "logs demo cmd", "file push demo INPUT /guest",
		"warm node", "warm ls", "warm rm --all", "warm history clear",
	} {
		t.Run(args, func(t *testing.T) {
			argv := strings.Fields(args)
			if i := indexOf(argv, "INPUT"); i >= 0 {
				argv[i] = src
			}
			var out bytes.Buffer
			err := Run(t.Context(), argv, nil, &out, io.Discard)
			require.ErrorContains(t, err, "HTTP 503")
			require.Empty(t, out.String())
		})
	}
	for _, args := range []string{"clone missing", "snapshot create missing", "inspect missing"} {
		err := Run(t.Context(), strings.Fields(args), nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, `sandbox "missing" not found`)
	}
}

func TestMalformedResponsesAreNotReportedAsSuccess(t *testing.T) {
	for _, tc := range []struct{ args, reply, want string }{
		{"create node -q", `{}`, "missing sandbox ID"},
		{"sandbox ensure demo --image node -q", `{"id":"sbx-old"}`, "outcome is uncertain"},
		{"sandbox tags demo", `{"id":"sbx-123"}`, "missing tags"},
		{"sandbox tags demo --set env=test", `{"tags":null}`, "outcome is uncertain"},
		{"exec demo -dq -- sh", `{"command":{"id":"cmd","sandbox_id":"other"}}`, "valid command identity"},
		{"file read demo /file", `[]`, "invalid file response"},
		{"file list demo", `{"output":123}`, "missing text"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/v1/sandboxes/resolve" {
					serveCLIResponse(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			})
			var out bytes.Buffer
			err := Run(t.Context(), strings.Fields(tc.args), nil, &out, io.Discard)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out.String())
		})
	}
}

func TestExplicitInputTakesPrecedenceOverStdin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "text")
	broken := iotest.ErrReader(io.ErrClosedPipe)
	_, err := readText(broken, "")
	require.ErrorIs(t, err, io.ErrClosedPipe)
	_, err = readText(broken, path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "--input")
	require.NoError(t, os.WriteFile(path, []byte("café\n"), 0600))
	got, err := readText(broken, path)
	require.NoError(t, err)
	require.Equal(t, "café\n", got)
}

func TestFileWriteRejectsEmptyInputPathBeforeReadingStdin(t *testing.T) {
	for _, args := range [][]string{{"--input="}, {"--input", ""}} {
		err := Run(t.Context(), append([]string{"file", "write", "demo", "/file"}, args...),
			iotest.ErrReader(io.ErrClosedPipe), io.Discard, io.Discard)
		require.ErrorContains(t, err, "--input")
	}
}

func TestHelpEntryPointsAndGroupFallbacks(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"--help"}, nil, &out, io.Discard))
	require.Contains(t, out.String(), "Common commands:")
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"help", "file", "push"}, nil, &out, io.Discard))
	require.Contains(t, out.String(), "TARGET LOCAL GUEST")
	for _, group := range []string{"", "completion", "file"} {
		out.Reset()
		require.NoError(t, Run(t.Context(), strings.Fields(group), nil, &out, io.Discard))
		require.Contains(t, out.String(), "Usage: opensbx"+strings.TrimRight(" "+group, " "))
	}
}

func TestCompletionScopeAndUnavailableTargets(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/snapshots" && r.URL.Path != "/v1/sandboxes" && r.URL.Path != "/v1/volumes" {
			t.Errorf("unexpected completion request %s", r.URL)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	for args, want := range map[string]string{
		"create --profile r":       "restricted\n:4\n",
		"file push demo local":     ":0\n",
		"file pull demo /src loc":  ":0\n",
		"file push demo local /to": ":4\n",
		"snapshot inspect sna":     ":4\n",
		"volume inspect cache":     ":4\n",
		"inspect dem":              ":4\n",
	} {
		var out bytes.Buffer
		require.NoError(t, Complete(strings.Fields(args), &out))
		require.Equal(t, want, out.String(), args)
	}
	t.Setenv("ADDR", "invalid")
	var out bytes.Buffer
	require.NoError(t, Complete([]string{"inspect", "x"}, &out))
	require.Equal(t, ":4\n", out.String())
}

func TestRelativeTimeBoundaries(t *testing.T) {
	now := time.Unix(0, 0)
	for delta, want := range map[time.Duration]string{
		-999 * time.Millisecond: "now", time.Second: "in 1s", -59 * time.Second: "59s ago",
		time.Minute: "in 1m", -119 * time.Second: "1m ago", -time.Hour: "1h ago", 25 * time.Hour: "in 25h",
	} {
		require.Equal(t, want, relative(now, now.Add(delta)), delta)
	}
	var out bytes.Buffer
	expires := time.Now().Add(90 * time.Minute)
	require.NoError(t, sandboxTable(&out, []models.SandboxSummary{{Image: "fallback", ExpiresAt: &expires, Ports: []string{"80/tcp", "53/udp"}}}))
	require.Contains(t, strings.Join(strings.Fields(out.String()), " "), "fallback in 1h 80/tcp, 53/udp")
}

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputFailuresReachCaller(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/snapshots", "/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"snap"}]`)
		case "/v1/runs":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = io.WriteString(w, "{\"type\":\"exit\",\"exit_code\":0}\n")
		default:
			serveCLIResponse(w, r)
		}
	})
	for _, args := range []string{"--help", "image", "image list --help", "ls", "snapshot ls", "volume ls", "logs demo cmd-1", "command wait demo cmd-1", "exec demo --json -- sh", "run node --json -- sh"} {
		err := Run(t.Context(), strings.Fields(args), nil, closedOutput{}, io.Discard)
		require.ErrorIs(t, err, io.ErrClosedPipe, args)
	}
}

func TestHumanOutputStopsAtFirstWriteError(t *testing.T) {
	value := map[string]any{"rows": []any{map[string]any{"id": "demo"}}}
	const expected = "rows: \n  id: demo\n"
	for limit := range len(expected) {
		var out bytes.Buffer
		err := output(limitedOutput{&out, limit}, value, false)
		require.ErrorIs(t, err, io.ErrShortWrite)
		require.Equal(t, expected[:limit], out.String())
	}
	require.Error(t, output(io.Discard, make(chan int), false))
	require.Error(t, output(io.Discard, json.Number("1e999"), false))
}

type limitedOutput struct {
	buf   *bytes.Buffer
	limit int
}

func (w limitedOutput) Write(p []byte) (int, error) {
	left := w.limit - w.buf.Len()
	if len(p) > left {
		w.buf.Write(p[:left])
		return left, io.ErrShortWrite
	}
	return w.buf.Write(p)
}
