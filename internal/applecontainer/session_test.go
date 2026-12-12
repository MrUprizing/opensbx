//go:build darwin || linux

package applecontainer

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

func TestDirectSessionChecksOwnerAndPreservesBinaryInput(t *testing.T) {
	const id = "opensbx-0123456789abcdef0123456789abcdef"
	state := "stopped"
	r := &scriptedRunner{t: t}
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		if args[0] == "list" {
			_, err := io.WriteString(out, listJSON(id, state, "[]"))
			return err
		}
		require.Equal(t, "running", state)
		require.Equal(t, []string{"exec", "--interactive", "--workdir=/tmp", "--env", "MODE=test", id, "cat", "--", "a b"}, args)
		_, err := io.Copy(out, in)
		return err
	}
	c, repo := testClient(t, r)
	req := sandbox.ProcessRequest{Command: "cat", Cwd: "/tmp", Env: map[string]string{"MODE": "test"}, Args: []string{"--", "a b"}}
	var out bytes.Buffer
	input := []byte{0, 0xff, 10, 13}
	s := sandbox.Session{Input: io.NopCloser(bytes.NewReader(input)), Out: &out, Err: io.Discard}
	_, err := c.Session(t.Context(), id, req, s)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.Empty(t, r.calls)
	require.NoError(t, repo.Save(database.Sandbox{ID: id, Name: id, Image: "node:24"}))
	_, err = c.Session(t.Context(), id, req, s)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	state = "running"
	code, err := c.Session(t.Context(), id, req, s)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, input, out.Bytes())
}

func TestTerminalRunnerUsesControllingPTYAndFilteredEnvironment(t *testing.T) {
	t.Setenv("API_KEY", "not-for-the-child")
	r := cliRunner{path: writeExecutableFixture(t, `test -t 0 && test -t 1 && test -t 2 || exit 1
test -z "$API_KEY" || exit 2
stty size
read line
printf 'guest:%s' "$line" >&2
exit 7
`)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	s := sandbox.Session{Input: io.NopCloser(strings.NewReader("hello\n")), Out: &out, Window: sandbox.Window{Width: 100, Height: 32}}
	err := r.terminal(ctx, nil, s, func() {})
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode())
	require.Contains(t, out.String(), "32 100")
	require.Contains(t, out.String(), "guest:hello")
}

func TestOutputOnlyTerminalAttachesAppleConsole(t *testing.T) {
	const id = "opensbx-0123456789abcdef0123456789abcdef"
	list := listJSON(id, "running", "[]")
	r := cliRunner{path: writeExecutableFixture(t, `if [ "$1" = list ]; then
  echo '`+list+`'
  exit
fi
test "$1 $2 $3 $4" = 'exec --interactive --tty `+id+`' || exit 1
test -t 0 || exit 2
shift 4
stty rows 0 cols 0
exec "$@"
`)}
	c, repo := testClient(t, r)
	require.NoError(t, repo.Save(database.Sandbox{ID: id, Name: id}))
	var out bytes.Buffer
	session := sandbox.Session{Out: &out, Window: sandbox.Window{Width: 80, Height: 24}}
	code, err := c.Session(t.Context(), id, sandbox.ProcessRequest{Command: "stty", Args: []string{"size"}}, session)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out.String(), "24 80")
}
