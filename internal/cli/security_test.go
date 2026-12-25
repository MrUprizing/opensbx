package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestConstrainedCreateSendsSecurityOnce(t *testing.T) {
	var requests atomic.Int32
	var got models.CreateSandboxRequest
	srv, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.RequestURI != "/v1/sandboxes" {
			t.Errorf("unexpected create request %s %s", r.Method, r.RequestURI)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		http.NotFound(w, r)
	})
	err := Run(t.Context(), []string{"create", "alpine", "--addr", addr, "--network", "none", "--storage", "2GiB",
		"--pids-limit", "64", "--read-only=false", "--drop-all-capabilities", "--no-new-privileges"}, strings.NewReader(""), io.Discard, io.Discard)
	srv.Close()
	require.ErrorContains(t, err, "404")
	require.Equal(t, int32(1), requests.Load())
	require.Equal(t, "none", got.Security.Network)
	require.False(t, *got.Security.ReadOnly)
	require.True(t, *got.Security.DropAllCapabilities && *got.Security.NoNewPrivileges)
	require.Equal(t, int64(64), *got.Resources.PIDs)
	require.Equal(t, int64(2048), *got.Resources.StorageMiB)
}

func TestEgressRunRejectsInvalidFlagsBeforeGuestCommand(t *testing.T) {
	for _, args := range [][]string{
		{"run", "node:24", "--network", "allowlist", "--allow-domain"},
		{"run", "node:24", "--network", "allowlist", "-x"},
		{"run", "node:24", "--network", "allowlist", "--allow-domain", "*.example"},
		{"run", "node:24", "--network", "none", "--allow-domain", "packages.example"},
		{"run", "node:24", "--network", "allowlist", "--allow-domain", "packages.example", "--profile", "restricted"},
		{"run", "node:24", "--network", "allowlist", "--allow-domain", "packages.example", "--port", "8080"},
		{"allowlist", "node:24", "--allow-domain", "packages.example"},
	} {
		err := Run(t.Context(), append(args, "--", "npm", "--help"), nil, io.Discard, io.Discard)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "OpenSBX at")
	}
}

func TestBoundedFileWriteInput(t *testing.T) {
	input := strings.NewReader(strings.Repeat("a", 2*models.MaxRequestBytes))
	_, err := readText(input, "")
	require.ErrorContains(t, err, "1 MiB")
	require.Positive(t, input.Len())
}

func TestFileWriteBoundsEncodedRequestBeforeMutation(t *testing.T) {
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("oversized JSON sent to %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-123","name":"demo"}]}`)
	})
	// Each newline takes two bytes in the encoded content, plus the envelope.
	input := strings.NewReader(strings.Repeat("\n", models.MaxRequestBytes/2))
	err := Run(t.Context(), []string{"file", "write", "demo", "/tmp/file", "--addr", addr}, input, io.Discard, io.Discard)
	require.ErrorContains(t, err, "encoded management request exceeds 1 MiB")
}
