//go:build linux

package main

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuestRequiresInit(t *testing.T) {
	if os.Args[0] == "/init" {
		main()
		return
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestGuestRequiresInit$")
	cmd.Args[0] = "/init"
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 125, exit.ExitCode())
	require.Equal(t, "opensbx: guest agent requires PID 1\n", string(out))
}
