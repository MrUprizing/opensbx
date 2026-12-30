package cli

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"opensbx/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrewarmReachesBackgroundAndForeground(t *testing.T) {
	for _, args := range [][]string{{"start", "--prewarm"}, {"--prewarm"}} {
		var parsed *config.Config
		hook := func(cfg *config.Config, _ io.Writer) error {
			parsed = cfg
			return nil
		}
		require.NoError(t, Execute(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard, ServerHooks{Start: hook, Foreground: hook}))
		require.True(t, parsed.Prewarm)
	}
}

func TestWarmOperations(t *testing.T) {
	const status = `{"image":"node:22","mode":"manual","ready":1,"target":1}`
	const list = `[` + status + `,{"image":"go","mode":"auto","paused":true,"ready":0,"target":2,"last_used":"2025-01-01T00:00:00Z"}]`
	const history = `{"enabled":true,"images":[{"image":"go","last_used":"2025-01-01T00:00:00Z"}]}`
	const metrics = `[{"runtime":"docker","image":"sha256:abc","creations":3,"average_provisioning_ms":12.5,"warm_hits":1,"warm_misses":2,"last_used":"2025-01-01T00:00:00Z"}]`
	for _, tc := range []struct {
		args, route, body, reply, want string
	}{
		{"node:22", "POST /v1/warm", `{"image":"node:22","count":1}`, status, "node:22: 1/1 ready in "},
		{"node:22 --count 8 --json", "POST /v1/warm", `{"image":"node:22","count":8}`, `{"image":"node:22","mode":"manual","ready":1,"target":8}`, `{"image":"node:22","mode":"manual","ready":1,"target":8}`},
		{"node:22 --network none --json", "POST /v1/warm", `{"image":"node:22","count":1,"security":{"network":"none"}}`, status, status},
		{"ls", "GET /v1/warm", "", list, "IMAGE READY TARGET MODE NETWORK LAST USED node:22 1 1 manual - go 0 2 auto (memory pressure)"},
		{"ls --json", "GET /v1/warm", "", list, list},
		{"metrics", "GET /v1/warm/metrics", "", metrics, "RUNTIME IMAGE CREATIONS AVERAGE HITS MISSES LAST USED docker sha256:abc 3 12.5ms 1 2"},
		{"metrics --json", "GET /v1/warm/metrics", "", metrics, metrics},
		{"rm node:22", "DELETE /v1/warm", `{"image":"node:22"}`, "", "status: removed\n"},
		{"rm --all --json", "DELETE /v1/warm", `{"all":true}`, "", `{"status":"removed"}`},
		{"history ls", "GET /v1/warm/history", "", history, "Prewarm history: on IMAGE LAST USED go"},
		{"history on --json", "POST /v1/warm/history/on", "", history, history},
		{"history off", "POST /v1/warm/history/off", "", `{"enabled":false,"images":[]}`, "Prewarm history: off\n"},
		{"history clear", "POST /v1/warm/history/clear", "", `{"enabled":true,"images":[]}`, "Prewarm history cleared.\n"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var calls atomic.Int32
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, tc.route, r.Method+" "+r.RequestURI)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				if tc.body == "" {
					assert.Empty(t, body)
				} else {
					assert.JSONEq(t, tc.body, string(body))
				}
				if tc.reply == "" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			})
			var out bytes.Buffer
			require.NoError(t, Run(t.Context(), strings.Fields("warm "+tc.args), nil, &out, io.Discard))
			require.Equal(t, int32(1), calls.Load())
			switch {
			case strings.Contains(tc.args, "--json"):
				require.JSONEq(t, tc.want, out.String())
			case strings.HasSuffix(tc.args, "ls"), tc.args == "metrics":
				require.Contains(t, strings.Join(strings.Fields(out.String()), " "), tc.want)
				require.Contains(t, out.String(), "ago")
			case tc.args == "node:22":
				require.True(t, strings.HasPrefix(out.String(), tc.want), out.String())
			default:
				require.Equal(t, tc.want, out.String())
			}
		})
	}
}

func TestWarmInvalidRemovalAndCountDoNotMutate(t *testing.T) {
	var requests atomic.Int32
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1) })
	for _, args := range [][]string{{"node:22", "--network", "allowlist"}, {"rm"}, {"rm", ""}, {"rm", "node:22", "--all"}, {"node:22", "--count", "0"}, {"node:22", "--count", "9"}, {"history", "clear", "node:22"}} {
		err := Run(t.Context(), append([]string{"--addr", addr, "warm"}, args...), strings.NewReader(""), io.Discard, io.Discard)
		require.Error(t, err, "%v", args)
	}
	require.Zero(t, requests.Load())
}
