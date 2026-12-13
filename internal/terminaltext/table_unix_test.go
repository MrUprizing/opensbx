//go:build darwin || linux

package terminaltext

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
)

type terminalOutput struct {
	io.Writer
	terminal *os.File
}

func (w terminalOutput) Unwrap() io.Writer { return w.terminal }

func TestTableStylesOnlyTerminalHeadersAndRespectsNoColor(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	t.Setenv("TERM", "xterm")
	t.Setenv("NO_COLOR", "")
	require.NoError(t, os.Unsetenv("NO_COLOR"))
	var buf bytes.Buffer
	out := terminalOutput{&buf, slave}
	require.NoError(t, Table(out, []string{"NAME"}, [][]string{{"demo"}}))
	require.Equal(t, "\x1b[1mNAME\x1b[0m\ndemo\n", buf.String())
	broken := errors.New("terminal disconnected")
	require.ErrorIs(t, Table(terminalOutput{failedWriter{broken}, slave}, []string{"NAME"}, nil), broken)

	buf.Reset()
	t.Setenv("NO_COLOR", "")
	require.NoError(t, Table(out, []string{"NAME"}, [][]string{{"demo"}}))
	require.Equal(t, "NAME\ndemo\n", buf.String())
}
