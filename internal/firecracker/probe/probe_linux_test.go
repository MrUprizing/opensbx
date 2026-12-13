package probe

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestKitTrustRejectsReplaceablePaths(t *testing.T) {
	dir := t.TempDir()
	link := dir + "/kernel"
	require.NoError(t, os.Symlink("/usr", link))
	require.Error(t, trusted(link, unix.S_IFDIR, false))
	require.Error(t, trusted("/usr", unix.S_IFREG, false))
	require.Error(t, trusted("/tmp", unix.S_IFDIR, false))
	require.NoError(t, trusted("/", unix.S_IFDIR, false))
	if os.Geteuid() != 0 {
		require.Error(t, trusted(dir, unix.S_IFDIR, false))
	}
}
