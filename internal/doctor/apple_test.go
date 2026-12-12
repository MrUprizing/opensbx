//go:build !windows

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppleProbeReportsOnlyMatchedSupportedVersions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		client, server string
		want           Status
	}{
		{"1.7.1", "1.7.1", Pass},
		{"1.4.1", "1.4.1", Pass},
		{"1.4.1", "1.7.1", Fail},
		{"1.7.2", "1.7.2", Fail},
	} {
		script := `#!/bin/sh
test "$*" = 'system status --format json' || exit 1
echo '{"status":"running","client":{"version":"` + tc.client + `"},"server":{"version":"` + tc.server + `"}}'
`
		if err := os.WriteFile(filepath.Join(dir, "container"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		var r Report
		appleContainerCheck(t.Context(), &r)
		if len(r.Checks) != 1 || r.Checks[0].Status != tc.want || (tc.want == Pass && !strings.Contains(r.Checks[0].Message, tc.client)) {
			t.Errorf("client=%s server=%s checks=%+v", tc.client, tc.server, r.Checks)
		}
	}
}
