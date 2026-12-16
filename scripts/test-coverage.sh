#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

coverage() {
  awk -v minimum=99 -f scripts/coverage.awk "$@"
}
reject() {
  if coverage "$@" >/dev/null 2>&1; then
    echo "Unexpected coverage success: $*" >&2
    exit 1
  fi
}

# Shared blocks can be hit by different test binaries and operating systems.
printf 'mode: set\np/a.go:1.1,2.2 98 0\np/a.go:1.1,2.2 98 1\np/b.go:1.1,2.2 1 0\n' > "$dir/a"
printf 'mode: set\r\np/a.go:1.1,2.2 98 0\r\np/b.go:1.1,2.2 1 1\r\n' > "$dir/b"
printf 'mode: set\np/c_linux.go:1.1,2.2 1 0\n' > "$dir/c"
coverage "$dir/a" "$dir/b" "$dir/c" | grep -Eq '^Total +99 +100 +99\.00%$'
reject "$dir/a" "$dir/c"

# A rounded display of 99.00% must not pass the threshold.
printf 'mode: set\np/a.go:1.1,2.2 98999 1\np/b.go:1.1,2.2 1001 0\n' > "$dir/rounded"
reject "$dir/rounded"

reject "$dir/a" "$dir/b" "$dir/missing"
for content in '' 'mode: set\n' 'mode: count\np/a.go:1.1,2.2 98 1\n' \
  'mode: set\ninvalid\n' 'mode: set\np/a.go:1.1,2.2 99 1\n'; do
  printf '%b' "$content" > "$dir/bad"
  reject "$dir/a" "$dir/bad" "$dir/b"
  reject "$dir/a" "$dir/b" "$dir/bad"
done
