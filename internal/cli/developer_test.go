package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestRunPreservesGuestArgumentsAndRequiresFinalStatus(t *testing.T) {
	for _, prefix := range [][]string{{"run"}, {"sandbox", "run"}} {
		request := make(chan models.RunRequest, 1)
		_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/v1/runs" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
			}
			var req models.RunRequest
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&req); err != nil {
				t.Error(err)
			}
			request <- req
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = io.WriteString(w, "{\"type\":\"stdout\",\"data\":\"AP8=\"}\n")
		})
		args := append(prefix, "local", "--addr", addr, "--network", "none", "--mount", "cache:/data", "--", "sh", "--mount", "guest", "--name", "dev", "--tag", "a=b", "--json", "", "--", "-h")
		var out bytes.Buffer
		err := Run(t.Context(), args, strings.NewReader(""), &out, io.Discard)
		require.ErrorContains(t, err, "before confirmed exit")
		require.Equal(t, []byte{0, 255}, out.Bytes())
		req := <-request
		require.Equal(t, []string{"--mount", "guest", "--name", "dev", "--tag", "a=b", "--json", "", "--", "-h"}, req.Exec.Args)
		require.Equal(t, []models.Mount{{Volume: "cache", Destination: "/data"}}, req.Sandbox.Mounts)
		require.Equal(t, "local", req.Sandbox.Image)
		require.Equal(t, "none", req.Sandbox.Security.Network)
	}
}

func TestGroupedFlagsCannotConsumeGuestSeparator(t *testing.T) {
	for _, invocation := range []string{"exec id -de", "command exec id -qde", "run local -ie", "sandbox run local -ite"} {
		var out bytes.Buffer
		args := append(strings.Fields(invocation), "--", "--help")
		err := Run(t.Context(), args, nil, &out, io.Discard)
		require.ErrorContains(t, err, "--env requires a value before --", invocation)
		require.Empty(t, out.String())
	}
}

func TestInvalidRunAndInteractiveFlagsFailBeforeDispatch(t *testing.T) {
	path := writeTemplate(t, "version: 1\nimage: local\nsecurity: {read_only: true}\n")
	for _, args := range [][]string{
		{"run", "local", "command"}, {"run", "--", "cmd"}, {"run", "local", "--template", path, "--", "cmd"},
		{"run", "--template", path, "--storage", "1GiB", "--", "cmd"},
		{"exec", "-itd", "id", "--", "sh"}, {"run", "-it", "local", "--json", "--", "sh"},
		{"run", "--quiet", "local", "--", "sh"},
		{"run", "--name", "dev", "local", "--", "sh"},
		{"sandbox", "run", "--tag", "a=b", "--template", path, "--", "sh"},
	} {
		t.Setenv("ADDR", "not-a-loopback-endpoint")
		err := Run(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard)
		require.Error(t, err, "%v", args)
		require.NotContains(t, err.Error(), "loopback", "%v", args)
	}
}
