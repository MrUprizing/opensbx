//go:build e2e

package e2e_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func (h *harness) workspace(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		".gitignore": "ignored\n!.env.local\n",
		".env.local": "secret",
		"ignored":    "private",
		"main.js":    "process.stdout.write('ready')",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0600))
	}
	var caps models.CapabilitiesResponse
	h.api(t, "GET", "/v1/capabilities", nil, 200, &caps)
	require.True(t, caps.Availability.Workspace)
	// /tmp already exists. A failed transfer must release the name for reuse.
	out, stderr, err := h.commandCLI(t, nil, "create", importedImage, "--name", "project", "--copy", dir, "--destination", "/tmp", "--quiet")
	require.Error(t, err, "%s", out)
	require.Contains(t, string(stderr), "workspace preparation failed")
	require.Empty(t, out)
	out, stderr, err = h.commandCLI(t, nil, "sandbox", "create", importedImage, "--name", "project", "--copy", dir, "--network", "none", "--quiet")
	require.NoError(t, err, "%s", stderr)
	id := strings.TrimSpace(string(out))
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, id)
	out, stderr, err = h.commandCLI(t, nil, "exec", id, "--cwd", "/workspace", "--", "sh", "-ec", "test ! -e .env.local; test ! -e ignored; node main.js")
	require.NoError(t, err, "%s", stderr)
	require.Equal(t, "ready", string(out))
	h.api(t, "DELETE", "/v1/sandboxes/"+id, nil, 204, nil)
}
