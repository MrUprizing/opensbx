package cli

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSeparatorGuardPreservesFlagValuesAndGuestArguments(t *testing.T) {
	root := newRoot(streams{}, ServerHooks{}, false)
	for _, args := range [][]string{
		{"exec", "id", "--cwd", "--env", "--", "--help"},
		{"exec", "id", "--cwd=--", "--", "--env", "--", "--help"},
		{"exec", "id", "-de", "-e", "--", "-help"},
		{"exec", "id", "-de=K=--", "--", "--env"},
		{"run", "local", "-iteK=V", "--", "-help"},
	} {
		require.NoError(t, guardSeparator(root, args), args)
	}
}

func TestSeparatorGuardRejectsMissingValuesBeforeHelpOrDispatch(t *testing.T) {
	for _, args := range [][]string{
		{"--addr", "--", "--help"},
		{"exec", "id", "--addr", "--", "--help"},
		{"command", "--json", "exec", "id", "--cwd", "--", "--help", "--", "sh"},
		{"sandbox", "run", "local", "-p", "--", "--help"},
		{"image", "export", "app", "--output", "--"},
	} {
		err := Run(t.Context(), args, nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, "requires a value before --", args)
	}
}

type shortWriter struct{ calls int }

func (w *shortWriter) Write([]byte) (int, error) {
	w.calls++
	return 1, nil
}

func TestOutputRetainsShortWriteAndStopsForwarding(t *testing.T) {
	dst := &shortWriter{}
	out := &checkedOutput{Writer: dst}
	n, err := out.Write([]byte("hello"))
	require.Equal(t, 1, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
	n, err = out.Write([]byte("world"))
	require.Zero(t, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.ErrorIs(t, out.Err, io.ErrShortWrite)
	require.Equal(t, 1, dst.calls)
}
