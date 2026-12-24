//go:build e2e

package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/models"
)

func (h *harness) developerWorkflow(t *testing.T) {
	cli := func(input []byte, args ...string) []byte {
		t.Helper()
		out, stderr, err := h.commandCLI(t, input, args...)
		require.NoError(t, err, "%s: stdout=%s stderr=%s", args, out, stderr)
		return out
	}
	diagnostics := cli(nil, "doctor", "--runtime", h.runtime, "--data-dir", h.data, "--json")
	require.Contains(t, string(diagnostics), "server-capabilities")
	require.Contains(t, string(diagnostics), "profile=compatible")
	require.NotContains(t, string(diagnostics), h.key)
	dir := t.TempDir()
	template := filepath.Join(dir, "example.yaml")
	require.NoError(t, os.WriteFile(template, []byte("version: 1\nimage: "+importedImage+"\nenv: {MODE: template}\nttl: 2m\n"), 0600))
	require.True(t, json.Valid(cli(nil, "template", "validate", template, "--json")))
	var created models.CreateSandboxResponse
	require.NoError(t, json.Unmarshal(cli(nil, "create", "--template", template, "--json"), &created))
	id := created.ID
	require.NotEmpty(t, id)
	require.NoError(t, h.captureOwnership())
	defer h.remove(t, id)
	for _, sep := range []string{"\u2028", "\u2029"} {
		raw := filepath.Join(dir, "literal.json")
		value := "a" + sep + "  b"
		require.NoError(t, os.WriteFile(raw, []byte(`{"version":1,"image":"`+importedImage+`","env":{"VALUE":"`+value+`"}}`), 0600))
		require.True(t, json.Valid(cli(nil, "template", "validate", raw, "--json")))
		require.Equal(t, value+"\n", string(cli(nil, "run", "--template", raw, "--", "printenv", "VALUE")))
	}
	before := h.api(t, "GET", "/v1/sandboxes", nil, 200, nil)
	out, stderr, err := h.commandCLI(t, nil, "run", "--json", "--template", template, "-e", "MODE=flag", "--", "sh", "-c", `printf "$MODE"; printf err >&2; exit 7`)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode(), "stdout=%s stderr=%s", out, stderr)
	require.JSONEq(t, `{"stdout":"flag","stderr":"err","exit_code":7}`, string(out))
	require.Contains(t, string(cli([]byte("hello\n"), "run", "-it", importedImage, "--", "sh", "-c", `test -t 0 && read x && printf "read:%s" "$x"`)), "read:hello")
	require.Contains(t, string(cli([]byte("partial"), "run", "-it", importedImage, "--", "sh", "-c", `value=$(timeout 5 cat) && printf "read:%s" "$value"`)), "read:partial")
	var initial, final struct {
		Sandboxes []models.SandboxSummary `json:"sandboxes"`
	}
	require.NoError(t, json.Unmarshal(before, &initial))
	h.api(t, "GET", "/v1/sandboxes", nil, 200, &final)
	require.Len(t, final.Sandboxes, len(initial.Sandboxes))
	expired, stream := h.openRun(t, 5)
	var event models.RunEvent
	require.NoError(t, json.NewDecoder(stream.Body).Decode(&event))
	require.NoError(t, stream.Body.Close())
	require.True(t, event.Type == "error" || event.Type == "exit" && event.ExitCode != nil && *event.ExitCode != 0, "unexpected TTL result: %+v", event)
	states, err := h.inventory()
	require.NoError(t, err)
	require.NotContains(t, states, expired, "TTL must remove the run before reporting completion")
	data := bytes.Repeat([]byte{0, 0xff, 0x1b, 10, 13}, 300000)
	require.Equal(t, "d t s r u g", string(cli(nil, "exec", id,
		"-e", "dir=d", "-e", "token=t", "-e", "stat=s", "-e", "rest=r", "-e", "start=u", "-e", "gate=g",
		"--", "sh", "-c", `printf '%s' "$dir $token $stat $rest $start $gate"`)))
	require.True(t, bytes.Equal(data, cli(data, "exec", "-i", id, "--", "cat")))
	require.Contains(t, string(cli(nil, "exec", "-t", id, "--", "sh", "-c", "test -t 1 && stty size")), "24 80")
	require.Equal(t, "done\r\n", string(cli(nil, "exec", "-t", id, "--", "sh", "-c", `timeout 5 cat && echo done`)))
	for _, tc := range []struct{ input, want string }{
		{"abc\x16", "abc\x16"}, {"abc\x16\x04", "abc\x04"}, {"abc\x16\x16", "abc\x16"},
	} {
		// Separate the guest's bytes from any terminal echo.
		out := cli([]byte(tc.input), "exec", "-it", id, "--", "sh", "-c", `value=$(timeout 5 cat) && printf 'read:%s:end' "$value"`)
		require.Contains(t, string(out), "read:"+tc.want+":end")
	}
	if h.runtime == "container" {
		for _, flags := range [][]string{nil, {"-i"}, {"-t"}, {"-it"}} {
			args := append([]string{"exec", id}, flags...)
			args = append(args, "-e", "MODE=override", "-e", "PATH=/missing", "-e", "PWD=/custom", "-e", "SHLVL=19", "-e", "IFS=", "--", "/bin/busybox", "env")
			env := "\n" + strings.ReplaceAll(string(cli(nil, args...)), "\r\n", "\n")
			for _, pair := range []string{"MODE=override", "PATH=/missing", "PWD=/custom", "SHLVL=19", "IFS="} {
				key, _, _ := strings.Cut(pair, "=")
				require.Equal(t, 1, strings.Count(env, "\n"+key+"="), "%v: %s", flags, env)
				require.Contains(t, env, "\n"+pair+"\n")
			}
		}
		require.Equal(t, "template\n", string(cli(nil, "exec", "-i", id, "--", "printenv", "MODE")))
		require.True(t, bytes.Equal(data, cli(data, "exec", "-i", id, "-e", "MODE=override", "--", "cat")))
		require.Equal(t, cli(nil, "exec", "-i", id, "--", "sh", "-c", "umask"), cli(nil, "exec", id, "--", "sh", "-c", "umask"))
	}
	src := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "empty"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(src, "file"), data, 0755))
	for _, name := range []string{"file", "tree"} {
		local := src
		if name == "file" {
			local = filepath.Join(src, "file")
		}
		guest := "/tmp/transfer $ " + name
		cli(nil, "file", "push", id, local, guest)
		dst := filepath.Join(dir, name)
		cli(nil, "file", "pull", id, guest, dst)
		if name == "tree" {
			require.DirExists(t, filepath.Join(dst, "empty"))
			dst = filepath.Join(dst, "file")
		}
		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		require.True(t, bytes.Equal(got, data))
		info, err := os.Stat(dst)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&0111)
	}
	tree := filepath.Join(dir, "deep")
	rel := filepath.Join(strings.Repeat("a/", 63), "leaf")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(tree, rel)), 0700))
	payload := []byte{0xff, 0, 42}
	require.NoError(t, os.WriteFile(filepath.Join(tree, rel), payload, 0600))
	for i, name := range []string{"a:b", `x\y`, "foo:bar", `a:tree\root`} {
		local := filepath.Join(tree, rel)
		guest := "/tmp/" + name
		dst := filepath.Join(dir, fmt.Sprintf("copy-%d", i))
		if i == 3 {
			local = tree
		}
		cli(nil, "file", "push", id, local, guest)
		cli(nil, "file", "pull", id, guest, dst)
		if local == tree {
			dst = filepath.Join(dst, rel)
		}
		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		require.Equal(t, payload, got)
	}
	cli(nil, "exec", id, "--", "sh", "-c", `mkdir -p /tmp/case/Docs /tmp/case/docs; echo A >/tmp/case/Docs/a; echo B >/tmp/case/docs/b`)
	dst := filepath.Join(dir, "case")
	_, stderr, err = h.commandCLI(t, nil, "file", "pull", id, "/tmp/case", dst)
	if _, probeErr := os.Stat(filepath.Join(dir, "SRC")); probeErr == nil {
		require.Error(t, err)
		require.Contains(t, string(stderr), "conflicting directory")
		require.NoDirExists(t, dst)
	} else {
		require.ErrorIs(t, probeErr, os.ErrNotExist)
		require.NoError(t, err, "%s", stderr)
		require.FileExists(t, filepath.Join(dst, "Docs", "a"))
		require.FileExists(t, filepath.Join(dst, "docs", "b"))
	}
}

// Wait for the daemon to confirm adoption, then capture the native identity
// before interrupting the stream or crashing its owner.
func (h *harness) openRun(t *testing.T, ttl int) (string, *http.Response) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", h.endpoint+"/v1/runs", bytes.NewBufferString(fmt.Sprintf(
		`{"sandbox":{"image":%q,"timeout":%d},"exec":{"command":"sleep","args":["200"]}}`, importedImage, ttl)))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, 200, resp.StatusCode)
	db, closeDB, err := h.database()
	require.NoError(t, err)
	defer closeDB()
	var row database.Sandbox
	require.NoError(t, db.Where("ephemeral = ?", true).First(&row).Error)
	require.NoError(t, h.captureOwnership())
	require.Equal(t, row.NativeID, h.owned[row.ID])
	return row.NativeID, resp
}
