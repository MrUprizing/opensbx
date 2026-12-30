package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMountPolicy(t *testing.T) {
	writer := Mount{Volume: "npm-cache", Destination: "/root/.npm"}
	reader := Mount{Volume: "npm-cache", Version: "stable", Destination: "/deps", ReadOnly: true}
	require.NoError(t, ValidateMounts([]Mount{writer, reader}, SecurityPolicy{}))
	require.NoError(t, ValidateMounts([]Mount{reader}, SecurityPolicy{ReadOnly: true}))
	for _, policy := range []SecurityPolicy{{ReadOnly: true}, {Profile: "restricted"}} {
		require.ErrorIs(t, ValidateMounts([]Mount{writer}, policy), ErrInvalidInput)
	}
	for _, d := range []string{"/", "/etc/resolv.conf", "/tmp", "/dev/x", "/proc", "/sys", "/run/lock", "/home/../root", "/home/", "relative", "/bad,readonly", "/root", "/root/.npm/bin"} {
		bad := reader
		bad.Destination = d
		require.ErrorIs(t, ValidateMounts([]Mount{writer, bad}, SecurityPolicy{}), ErrInvalidInput, d)
	}
	for _, bad := range []Mount{{Volume: "/host", Destination: "/dir"}, {Volume: "v", ReadOnly: true, Destination: "/dir"}, {Volume: "v", Version: "rev", Destination: "/dir"}} {
		require.ErrorIs(t, ValidateMounts([]Mount{bad}, SecurityPolicy{}), ErrInvalidInput)
	}
	require.ErrorIs(t, ValidateMounts(make([]Mount, MaxMounts+1), SecurityPolicy{}), ErrInvalidInput)
}
