//go:build darwin || linux

package images

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"opensbx/internal/testsupport"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
)

type imageTerminal struct {
	bytes.Buffer
	tty io.Writer
}

func (out *imageTerminal) Unwrap() io.Writer { return out.tty }

func TestImageTerminalShowsTableUnlessJSONRequested(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	t.Setenv("NO_COLOR", "")
	dir := t.TempDir()
	archive, p := testsupport.OCIArchive(t)
	s, err := Open(dir)
	require.NoError(t, err)
	require.NoError(t, s.Import(t.Context(), archive, fixtureRef, p))
	a, err := s.Resolve(t.Context(), fixtureRef, p)
	require.NoError(t, err)
	for _, args := range [][]string{{"list"}, {"inspect", fixtureRef}} {
		for _, asJSON := range []bool{false, true} {
			out := &imageTerminal{tty: slave}
			cmd := NewCommand(dir)
			cmd.PersistentFlags().Bool("json", asJSON, "Output JSON")
			cmd.SetOut(out)
			cmd.SetArgs(append(args, "--platform", p.String()))
			require.NoError(t, cmd.ExecuteContext(t.Context()))
			require.Contains(t, out.String(), fixtureRef)
			require.Contains(t, out.String(), a.Root.Digest.String())
			require.Equal(t, asJSON, json.Valid(out.Bytes()))
			if !asJSON {
				require.Contains(t, out.String(), "REFERENCES")
				require.Contains(t, out.String(), "SIZE")
				if args[0] == "inspect" {
					require.Contains(t, out.String(), "CREATED")
					require.Contains(t, out.String(), p.String())
				}
			}
		}
	}
}
