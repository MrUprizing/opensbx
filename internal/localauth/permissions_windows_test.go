package localauth

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestPrivateFileRejectsEmbeddedNUL(t *testing.T) {
	dir := t.TempDir()
	file, err := createPrivate(dir + "\x00other")
	require.Error(t, err)
	require.Nil(t, file)
}

func TestRejectKeyReadableByEveryone(t *testing.T) {
	dir := t.TempDir()
	_, err := EnsureKey(dir)
	require.NoError(t, err)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;WD)")
	require.NoError(t, err)
	acl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(filepath.Join(dir, keyFile), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
	_, err = EnsureKey(dir)
	require.ErrorContains(t, err, "restrict access")
}
