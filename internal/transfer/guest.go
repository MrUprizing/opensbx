package transfer

import (
	"path"
	"strings"
	"unicode/utf8"
)

func ValidDestination(guest string) bool {
	return utf8.ValidString(guest) && path.IsAbs(guest) && guest != "/" &&
		path.Clean(guest) == guest && !strings.ContainsAny(guest, "\x00\r\n")
}

// PutScript runs in the guest only. The destination, byte count and mode
// are positional arguments. Publish only a complete tree at a new path.
const PutScript = `set -eu
dest=$1
parent=$(dirname -- "$dest")
mkdir -p -- "$parent"
if [ -e "$dest" ] || [ -L "$dest" ]; then exit 1; fi
tmp=$(mktemp -d "$parent/.opensbx-transfer.XXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
cat > "$tmp/data"
test "$(wc -c < "$tmp/data")" -eq "$2"
if [ "$3" = tar ]; then
  mkdir "$tmp/tree"
  tar -xpf "$tmp/data" -C "$tmp/tree"
  mkdir -- "$dest"
  if ! mv -T -- "$tmp/tree" "$dest"; then
    rmdir -- "$dest"
    exit 1
  fi
else
  chmod "$3" "$tmp/data"
  ln -T -- "$tmp/data" "$dest"
fi`
