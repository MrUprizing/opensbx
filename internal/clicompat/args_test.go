package clicompat

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestPersistentFlagValuesAndGuestArgumentsAreOpaque(t *testing.T) {
	root := &cobra.Command{Use: "tool"}
	root.PersistentFlags().StringP("output", "o", "", "")
	root.PersistentFlags().BoolP("quiet", "q", false, "")
	root.AddCommand(&cobra.Command{Use: "exec", Aliases: []string{"run"}})
	args := []string{"-output", "-help", "run", "-o", "-help", "-help", "--", "-help"}
	got, err := Args(root, args)
	require.NoError(t, err)
	require.Equal(t, []string{"--output", "-help", "run", "-o", "-help", "--help", "--", "-help"}, got)
	require.Equal(t, "-output", args[0])
	_, err = Args(root, []string{"exec", "-o", "--", "-help"})
	require.ErrorContains(t, err, "--output requires a value")
	// Unknown flags belong to Cobra and cannot consume a following CLI flag.
	got, err = Args(root, []string{"exec", "-z", "-help"})
	require.NoError(t, err)
	require.Equal(t, []string{"exec", "-z", "--help"}, got)
	for _, args := range [][]string{
		{"exec", "-qo", "-help", "--", "-help"},
		{"exec", "-qo=--", "--", "-help"},
		{"exec", "-qovalue", "--", "-help"},
	} {
		got, err := Args(root, args)
		require.NoError(t, err)
		require.Equal(t, args, got)
	}
}

type shortWriter struct{ calls int }

func (w *shortWriter) Write([]byte) (int, error) {
	w.calls++
	return 1, nil
}

func TestOutputRetainsShortWriteAndStopsForwarding(t *testing.T) {
	dst := &shortWriter{}
	out := &Output{Writer: dst}
	n, err := out.Write([]byte("hello"))
	require.Equal(t, 1, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
	n, err = out.Write([]byte("world"))
	require.Zero(t, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.ErrorIs(t, out.Err, io.ErrShortWrite)
	require.Equal(t, 1, dst.calls)
}
