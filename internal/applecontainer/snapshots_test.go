package applecontainer

import (
	"bytes"
	"io"
	"opensbx/internal/testsupport"
	"strings"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestSnapshotOnlyExportsStoppedOwnedFilesystem(t *testing.T) {
	const id = "opensbx-0123456789abcdef0123456789abcdef"
	stopped := listJSON(id, "stopped", "[]")
	for _, tc := range []struct{ name, inventory string }{
		{"stopped", stopped},
		{"stopping", listJSON(id, "stopping", "[]")},
		{"different owner", strings.Replace(stopped, `"io.opensbx.managed":"`+id+`"`, `"io.opensbx.managed":"other"`, 1)},
		{"mount", strings.Replace(stopped, `"Image":`, `"Mounts":[{"Destination":"/data"}],"Image":`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &scriptedRunner{t: t}
			c, repo := testClient(t, r)
			require.NoError(t, repo.CreateOwnership(database.Sandbox{
				ID: "public", NativeID: id, RuntimeKind: "container", AttemptToken: id, Security: testsupport.CompatiblePolicy(),
			}))
			r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
				if args[0] == "list" {
					_, err := io.WriteString(out, tc.inventory)
					return err
				}
				require.Equal(t, "stopped", tc.name)
				require.Equal(t, []string{"export", id}, args)
				_, err := out.Write([]byte{0, 255})
				return err
			}
			var buf bytes.Buffer
			limits, err := c.ExportRootFS(t.Context(), id, &buf)
			if tc.name != "stopped" {
				require.Error(t, err)
				require.Empty(t, buf.Bytes())
				return
			}
			require.NoError(t, err)
			require.Equal(t, sandbox.ResourceLimits{CPUs: 1, MemoryMB: 1024}, limits)
			require.Equal(t, []byte{0, 255}, buf.Bytes())
		})
	}
}
