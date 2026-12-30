package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureUsesOneRequestAndReturnsServerAction(t *testing.T) {
	const creation = `{
		"name":"dev","image":"node:22","tags":{"team":"web","env":"new"},
		"mounts":[{"volume":"npm-cache","destination":"/root/.npm"}],
		"ports":["8080","53/udp"],"env":["A=1,2"],"timeout":120,
		"resources":{"memory":512,"cpus":1.5,"pids":32,"storage_mib":2048},
		"security":{"profile":"compatible","network":"default","read_only":false,
			"drop_all_capabilities":true,"no_new_privileges":true}
	}`
	for _, tc := range []struct {
		action, state string
		status        int
		flags         []string
	}{
		{"created", "running", http.StatusCreated, nil},
		{"reused", "stopped", http.StatusOK, []string{"--json"}},
		{"started", "running", http.StatusOK, []string{"--start", "--quiet"}},
		{"conflict", "", http.StatusConflict, []string{"--start", "--json"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			want := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(creation), &want))
			if indexOf(tc.flags, "--start") >= 0 {
				want["start"] = true
			}
			reply := fmt.Sprintf(`{"action":%q,"sandbox":{"id":"sbx-1","name":"dev","image":"sha256:abc","state":%q,"ports":[],"url":"","tags":{"env":"existing"}}}`, tc.action, tc.state)
			var calls atomic.Int32
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, "POST /v1/sandboxes/ensure", r.Method+" "+r.RequestURI)
				assert.Equal(t, "Bearer cli-fixture-key", r.Header.Get("Authorization"))
				var got map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
				assert.Equal(t, want, got)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status == http.StatusConflict {
					_, _ = io.WriteString(w, `{"message":"isolation policy differs"}`)
					return
				}
				_, _ = io.WriteString(w, reply)
			})
			args := []string{"sandbox", "ensure", "dev", "--image", "node:22", "--tag", "team=web", "--tag", "env=new",
				"--mount", "npm-cache:/root/.npm",
				"-p", "8080", "--port", "53/udp", "--ttl", "2m", "-e", "A=1,2", "--memory", "512MiB", "--cpus", "1.5",
				"--pids-limit", "32", "--storage", "2GiB", "--profile", "compatible", "--network", "default",
				"--read-only=false", "--drop-all-capabilities", "--no-new-privileges"}
			var out bytes.Buffer
			err := Run(t.Context(), append(args, tc.flags...), nil, &out, io.Discard)
			require.Equal(t, int32(1), calls.Load())
			if tc.status == http.StatusConflict {
				require.ErrorContains(t, err, "HTTP 409: isolation policy differs")
				require.Empty(t, out.String())
				return
			}
			require.NoError(t, err)
			switch tc.action {
			case "created":
				require.Contains(t, out.String(), "action: created")
				require.Contains(t, out.String(), "id: sbx-1")
			case "reused":
				require.JSONEq(t, reply, out.String())
			case "started":
				require.Equal(t, "sbx-1\n", out.String())
			}
		})
	}
}

func TestListRepeatsTagFiltersAndKeepsTagsInJSON(t *testing.T) {
	const reply = `{"sandboxes":[{"id":"sbx-1","name":"dev","image":"local","state":"running","status":"running","ports":[],"tags":{"team":"web","note":"a+b & c=d,#"}}]}`
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET /v1/sandboxes", r.Method+" "+r.URL.Path)
		assert.Equal(t, url.Values{"tag": {"team=web", "note=a+b & c=d,#"}}, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	})
	var out bytes.Buffer
	filters := []string{"--tag", "team=web", "--tag", "note=a+b & c=d,#"}
	require.NoError(t, Run(t.Context(), append([]string{"ls", "--json"}, filters...), nil, &out, io.Discard))
	require.JSONEq(t, reply, out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), append([]string{"sandbox", "list", "-q"}, filters...), nil, &out, io.Discard))
	require.Equal(t, "sbx-1\n", out.String())
}

func TestSandboxTagsViewReplaceClearAndInspect(t *testing.T) {
	const detail = `{"id":"sbx-123","name":"demo","tags":{"env":"test","note":"before\u001b[2Jafter"}}`
	const view = `{"tags":{"env":"test","note":"before\u001b[2Jafter"}}`
	const replace = `{"tags":{"team":"api","note":"a,b=c","empty":""}}`
	const clear = `{"tags":{}}`
	for _, tc := range []struct {
		args, body, want string
	}{
		{"sandbox tags demo --json", "", view},
		{"sandbox tags sbx-1", "", `note: before\x1b[2Jafter`},
		{"sandbox tags demo --clear=false --json", "", view},
		{"sandbox tags demo --set team=api --set note=a,b=c --set empty= --json", replace, replace},
		{"sandbox tags sbx-123 --clear --json", clear, clear},
		{"sandbox tags demo --clear", clear, "tags: {}"},
		{"inspect demo --json", "", detail},
		{"sandbox inspect demo", "", `note: before\x1b[2Jafter`},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var calls atomic.Int32
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					assert.Equal(t, "GET /v1/sandboxes/resolve", r.Method+" "+r.URL.Path)
					assert.NotEmpty(t, r.URL.Query().Get("target"))
					serveCLIResponse(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.body == "" {
					assert.Equal(t, "GET /v1/sandboxes/sbx-123", r.Method+" "+r.RequestURI)
					_, _ = io.WriteString(w, detail)
					return
				}
				assert.Equal(t, "PUT /v1/sandboxes/sbx-123/tags", r.Method+" "+r.RequestURI)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, tc.body, string(body))
				_, _ = io.WriteString(w, tc.body)
			})
			var out bytes.Buffer
			require.NoError(t, Run(t.Context(), strings.Fields(tc.args), nil, &out, io.Discard))
			require.Equal(t, int32(2), calls.Load())
			if strings.Contains(tc.args, "--json") {
				require.JSONEq(t, tc.want, out.String())
			} else {
				require.Contains(t, out.String(), tc.want)
				require.NotContains(t, out.String(), "\x1b")
			}
		})
	}
}

func TestSandboxIdentityErrorsAreOffline(t *testing.T) {
	useCLI(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
	})
	for _, args := range []string{
		"create local --name=", "clone demo --name Invalid", "snapshot restore base --yes --name sbx-reserved",
		"clone demo --tag invalid", "create local --tag a=1 --tag a=2", "ls --tag =empty", "ls --tag a=x --tag a=y",
		"sandbox tags demo --set env=x --clear", "sandbox tags demo --set=", "sandbox tags demo --quiet",
		"sandbox tags demo --set a=1 --set a=2", "sandbox tags missing --set team=bad\x1b",
		"sandbox ensure dev", "sandbox ensure --image local", "sandbox ensure dev --image=",
		"sandbox ensure --image local Bad", "sandbox ensure dev --image local --json --quiet",
		"sandbox ensure dev --image local --profile restricted -p 80", "sandbox ensure dev --image local --tag invalid",
		"sandbox ensure dev --image local --snapshot base", "sandbox ensure dev --image local --name other",
		"create local --start", "snapshot create demo --tag team=api",
	} {
		var out bytes.Buffer
		require.Error(t, Run(t.Context(), strings.Fields(args), nil, &out, io.Discard), args)
		require.Empty(t, out.String(), args)
	}
}
