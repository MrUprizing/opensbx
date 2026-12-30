package cli

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestWorkspaceDryRunSkipsClientAndEscapesTerminal(t *testing.T) {
	t.Setenv("API_KEY", "")
	t.Setenv("ADDR", "invalid")
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "README"), []byte("hello"), 0600))
	args := []string{"create", "node:22", "--copy", src, "--dry-run", "--destination", "/src\x1b[2J", "--data-dir", "invalid\x00directory"}
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), args, nil, &out, io.Discard))
	require.Contains(t, out.String(), `destination: /src\x1b[2J`)
	require.NotContains(t, out.String(), "\x1b")
	require.Contains(t, out.String(), "README")
	require.Contains(t, out.String(), "files: 1")
	require.Contains(t, out.String(), "bytes: 5")
	out.Reset()
	require.NoError(t, Run(t.Context(), append([]string{"sandbox", "--json"}, args...), nil, &out, io.Discard))
	require.JSONEq(t, `{"destination":"/src\u001b[2J","files":1,"directories":0,"bytes":5,"excluded":0,"paths":["README"]}`, out.String())
	require.ErrorIs(t, Run(t.Context(), args, nil, closedOutput{}, io.Discard), io.ErrClosedPipe)
	require.Error(t, Run(t.Context(), append(args, "--copy", filepath.Join(src, "missing")), nil, io.Discard, io.Discard))
}

func TestWorkspaceFlagsRequireExactlyOneImageSource(t *testing.T) {
	t.Setenv("ADDR", "invalid")
	for _, cmd := range []string{
		"create --copy .", "create image --copy=", "create image --git=", "create image --tarball= --sha256 abc",
		"create image --copy . --git url", "create image --git url --tarball url --sha256 abc",
		"create image --copy . --tarball url --sha256 abc", "create image --tarball url",
		"create image --sha256 abc", "create image --git url --sha256 abc", "create image --tarball url --sha256=",
		"create image --ref main", "create image --git url --ref=", "create image --copy . --ref main",
		"create image --dry-run", "create image --git url --dry-run", "create image --tarball url --sha256 abc --dry-run",
		"create image --copy . --dry-run -q", "create image --copy . --dry-run --ttl invalid",
		"create image --copy . --port 80", "create image --git url --read-only", "create image --copy . --profile restricted",
		"create image --destination /workspace", "create image --copy . --destination=",
		"create image --copy . --destination /", "create image --git url --destination /src/../app",
		"sandbox create image --copy . --dry-run --destination relative",
		"create --template missing.yml --copy .", "create --template missing.yml --git url",
		"snapshot restore base --yes --copy .", "snapshot restore base --yes --tarball url --sha256 abc",
		"snapshot create demo --copy .", "run image --git url -- true", "sandbox ensure name --image image --copy .",
	} {
		var out bytes.Buffer
		err := Run(t.Context(), strings.Fields(cmd), nil, &out, io.Discard)
		require.Error(t, err, cmd)
		require.NotContains(t, err.Error(), "--addr", cmd)
		require.NotContains(t, err.Error(), "open missing.yml", cmd)
		require.Empty(t, out.String(), cmd)
	}
	err := Run(t.Context(), []string{"create", "  ", "--copy", ".", "--dry-run"}, nil, io.Discard, io.Discard)
	require.ErrorContains(t, err, "IMAGE")
}

func TestWorkspaceSourceFailuresDoNotCreateSandbox(t *testing.T) {
	useCLI(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.RequestURI)
	})
	stage := t.TempDir()
	t.Setenv("TMPDIR", stage)
	t.Setenv("TMP", stage)
	t.Setenv("TEMP", stage)
	for _, flags := range [][]string{
		{"--copy", filepath.Join(stage, "missing")},
		{"--git", "file:///repo"},
		{"--git", "https://github.com/example/repo", "--ref", ".."},
		{"--tarball", "https://127.0.0.1/archive.tar", "--sha256", strings.Repeat("0", 64)},
		{"--tarball", "https://127.0.0.1/archive.tar", "--sha256", "abc"},
	} {
		var out bytes.Buffer
		err := Run(t.Context(), append([]string{"create", "image"}, flags...), nil, &out, io.Discard)
		require.Error(t, err, flags)
		require.Empty(t, out.String())
		entries, err := os.ReadDir(stage)
		require.NoError(t, err)
		require.Empty(t, entries)
	}
	require.NoError(t, os.Remove(stage))
	err := Run(t.Context(), []string{"create", "image", "--copy", "."}, nil, io.Discard, io.Discard)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWorkspaceCommitOutput(t *testing.T) {
	commit := strings.Repeat("abcd", 10)
	result := models.CreateSandboxResponse{
		Action: "created", Commit: commit, CreatedSandbox: models.CreatedSandbox{ID: "sbx-1"},
	}
	var out bytes.Buffer
	require.NoError(t, created(&out, result.ID, result, &options{}))
	require.Contains(t, out.String(), "commit: "+commit+"\n")
	out.Reset()
	require.NoError(t, created(&out, result.ID, result, &options{json: true}))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &payload))
	require.Equal(t, commit, payload["commit"])
	out.Reset()
	require.NoError(t, created(&out, result.ID, result, &options{quiet: true}))
	require.Equal(t, "sbx-1\n", out.String())
}

func TestWorkspaceCopyUploadsOnceWithCreateOptions(t *testing.T) {
	for _, tc := range []struct {
		cmd, flags, destination string
	}{
		{"create", "-q", "/workspace"},
		{"sandbox create", "--destination /app --json", "/app"},
		{"create", "--destination /app", "/app"},
	} {
		t.Run(tc.cmd+" "+tc.flags, func(t *testing.T) {
			src := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(src, "README"), []byte("hello"), 0600))
			var calls atomic.Int32
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, "POST /v1/sandboxes/workspace", r.Method+" "+r.RequestURI)
				assert.Equal(t, "Bearer cli-fixture-key", r.Header.Get("Authorization"))
				reader, err := r.MultipartReader()
				if !assert.NoError(t, err) {
					return
				}
				part, err := reader.NextPart()
				if !assert.NoError(t, err) {
					return
				}
				data, err := io.ReadAll(part)
				assert.NoError(t, err)
				assert.JSONEq(t, `{
					"destination":"`+tc.destination+`","image":"node:22","name":"demo","tags":{"team":"api"},
					"mounts":[{"volume":"cache","destination":"/cache"}],
					"timeout":180,"ports":null,"env":["A=1"],"resources":{"memory":512},"security":{"profile":"compatible"}
				}`, string(data))
				part, err = reader.NextPart()
				if !assert.NoError(t, err) {
					return
				}
				tr := tar.NewReader(part)
				hdr, err := tr.Next()
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "README", hdr.Name)
				data, err = io.ReadAll(tr)
				assert.NoError(t, err)
				assert.Equal(t, "hello", string(data))
				_, err = tr.Next()
				assert.ErrorIs(t, err, io.EOF)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sbx-1","name":"demo\u001b[2J"}}`)
			})
			args := append(strings.Fields(tc.cmd), "node:22", "--copy", src, "--name", "demo", "--tag", "team=api",
				"--mount", "cache:/cache",
				"--ttl", "3m", "-e", "A=1", "--memory", "512MiB", "--profile", "compatible")
			var out bytes.Buffer
			require.NoError(t, Run(t.Context(), append(args, strings.Fields(tc.flags)...), nil, &out, io.Discard))
			require.Equal(t, int32(1), calls.Load())
			switch {
			case tc.flags == "-q":
				require.Equal(t, "sbx-1\n", out.String())
			case strings.Contains(tc.flags, "--json"):
				var result models.CreateSandboxResponse
				require.NoError(t, json.Unmarshal(out.Bytes(), &result))
				require.Equal(t, "sbx-1", result.ID)
				require.Equal(t, "demo\x1b[2J", result.Name)
			default:
				require.Contains(t, out.String(), `name: demo\x1b[2J`)
			}
		})
	}
}
