//go:build linux

package guest

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestValidateConfigRejectsMalformedFields(t *testing.T) {
	tests := []struct {
		name string
		edit func(*gp.Config)
	}{
		{"unsupported version", func(c *gp.Config) { c.Security.Version = 2 }},
		{"storage", func(c *gp.Config) { c.Security.StorageMiB = 1 }},
		{"profile", func(c *gp.Config) { c.Security.Profile = "unknown" }},
		{"network", func(c *gp.Config) { c.Security.Network = "bridge" }},
		{"negative pids", func(c *gp.Config) { c.Security.PIDs = -1 }},
		{"read only tmp mismatch", func(c *gp.Config) { c.Security.ReadOnly = true }},
		{"relative working directory", func(c *gp.Config) { c.WorkingDir = "relative" }},
		{"nul working directory", func(c *gp.Config) { c.WorkingDir = "/x\x00y" }},
		{"too many env vars", func(c *gp.Config) { c.Env = make([]string, 1025) }},
		{"too much environment", func(c *gp.Config) {
			c.Env = []string{"A=" + string(make([]byte, 128<<10))}
		}},
		{"missing env delimiter", func(c *gp.Config) { c.Env = []string{"A"} }},
		{"empty env key", func(c *gp.Config) { c.Env = []string{"=value"} }},
		{"network without address", func(c *gp.Config) { c.Gateway = "10.0.0.1" }},
		{"ipv6 network", func(c *gp.Config) { c.Address = "2001:db8::/64" }},
		{"network disabled", func(c *gp.Config) {
			c.Security.Network = "none"
			c.Address = "10.0.0.2/24"
		}},
		{"invalid gateway", func(c *gp.Config) {
			c.Address = "10.0.0.2/24"
			c.Gateway = "not-an-ip"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := gp.Config{}
			tt.edit(&c)
			require.Error(t, validateConfig(c))
		})
	}
}

func TestLookupRequiresRegularBoundedAccountFiles(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.Mkdir("etc", 0755))
	missing, err := lookup(root, "etc/missing", "user", 7)
	require.NoError(t, err)
	require.Nil(t, missing)
	require.NoError(t, root.WriteFile("etc/data", []byte("user:x:12:34::/:/bin/sh\n"), 0600))
	entry, err := lookup(root, "etc/data", "12", 7)
	require.NoError(t, err)
	require.Equal(t, "user", entry[0])
	entry, err = lookup(root, "etc/data", "bad", 7)
	require.NoError(t, err)
	require.Nil(t, entry)
	if os.Geteuid() != 0 {
		require.NoError(t, root.Chmod("etc/data", 0))
		_, err = lookup(root, "etc/data", "user", 7)
		require.ErrorIs(t, err, os.ErrPermission)
	}
	require.NoError(t, root.Remove("etc/data"))
	require.NoError(t, root.Symlink("/etc/passwd", "etc/data"))
	_, err = lookup(root, "etc/data", "user", 7)
	require.Error(t, err)
}

func TestResolveUserRejectsInvalidExplicitGroup(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.ErrorIs(t, func() error { _, err := resolveUser(root, ":12"); return err }(), sandbox.ErrInvalidInput)
	_, err = resolveUser(root, "12:")
	require.Error(t, err)
}

func TestResolveDefaultUserAndMalformedAccounts(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	user, err := resolveUser(root, "")
	require.NoError(t, err)
	require.Equal(t, credentials{Home: "/root"}, user)
	require.NoError(t, root.Mkdir("etc", 0755))
	require.NoError(t, root.WriteFile("etc/passwd", []byte("# comment\nroot:x:0:invalid::/home/root:/bin/sh\n"), 0600))
	_, err = resolveUser(root, "")
	require.EqualError(t, err, "invalid OCI primary group")
}
