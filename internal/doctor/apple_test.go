//go:build !windows

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppleHostAndServiceDiagnosticsAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		version string
		status  Status
	}{
		{"", Warning},
		{"15.7.1", Fail},
		{"26.0", Pass},
	} {
		t.Run("macOS "+tc.version, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			if tc.version != "" {
				script := "#!/bin/sh\ntest \"$*\" = -productVersion || exit 1\necho " + tc.version
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sw_vers"), []byte(script), 0700))
			}
			r := Report{Runtime: "container", Platform: "darwin/arm64"}
			runtimeCheck(t.Context(), &r)
			require.Len(t, r.Checks, 2)
			require.Equal(t, "host-version", r.Checks[0].Name)
			require.Equal(t, tc.status, r.Checks[0].Status)
			require.Equal(t, "runtime", r.Checks[1].Name)
			require.Equal(t, Fail, r.Checks[1].Status)
			require.Contains(t, r.Checks[1].Fix, "container system start")
		})
	}
}

func TestRunLocalBoundsOutputAndRedactsFailures(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("API_KEY", "secret")
	script := `#!/bin/sh
test -z "$API_KEY" || exit 2
echo "private diagnostic" >&2
printf '%070000d' 0
test "$1" = success
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "probe"), []byte(script), 0700))
	out, err := runLocal(t.Context(), "probe", "success")
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("0", probeOutputLimit), string(out))
	out, err = runLocal(t.Context(), "probe", "failure")
	require.Nil(t, out)
	require.EqualError(t, err, "local probe failed")
}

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
