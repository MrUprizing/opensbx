package runtimeio

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"opensbx/internal/sandbox"
)

// Paths are always positional data. For a missing path, check the nearest
// existing ancestor before reporting absence: an unsearchable parent or a
// dangling parent link must not masquerade as a missing file.
const (
	FilePath    = `case "$1" in /*) ;; *) set -- "./$1";; esac; `
	checkParent = `
p=${1%/*}
p=${p:-/}
while [ ! -e "$p" ]; do
  [ ! -L "$p" ] || exit 1
  case "$p" in */*) p=${p%/*}; p=${p:-/};; *) exit 1;; esac
done
[ -d "$p" ] || exit 45
[ -x "$p" ] || exit 1
`
	existingPath = `if [ ! -e "$1" ]; then
  [ ! -L "$1" ] || exit 1
` + checkParent + `
  exit 44
fi
`
	ReadFileScript    = existingPath + `[ ! -d "$1" ] || exit 45; exec cat "$1"`
	ListDirScript     = existingPath + `[ -d "$1" ] || exit 45; exec ls -la "$1"`
	MakeParentsScript = `[ ! -d "$1" ] || exit 45; ` + checkParent + `mkdir -p "${1%/*}/"`
)

func ValidateGuestPath(path string) error {
	if path == "" || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
		return fmt.Errorf("%w: guest path must be nonempty UTF-8 and contain no NUL", sandbox.ErrInvalidInput)
	}
	return nil
}

// Only the checked guest scripts reserve these statuses.
func FileExitError(script string, code int) error {
	switch code {
	case 44:
		if script == ReadFileScript || script == ListDirScript {
			return sandbox.ErrPathNotFound
		}
	case 45:
		if script == ReadFileScript || script == ListDirScript || strings.HasPrefix(script, MakeParentsScript) {
			return fmt.Errorf("%w: incompatible guest path type", sandbox.ErrInvalidInput)
		}
	}
	return nil
}
