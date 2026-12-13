#!/usr/bin/env bash
# Build the offline converter for the host architecture on Ubuntu 24.04.
# Use only the distribution's trusted tar, shared libraries and static BusyBox.
set -euo pipefail
cd "$(dirname "$0")"
if ldd /usr/bin/busybox &>/dev/null; then
  echo "Install busybox-static to build the rootfs converter" >&2
  exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/initrd"/{bin,dev,rootfs,proc}
install -m 0755 init "$tmp/initrd/init"
cp /usr/bin/{busybox,tar} "$tmp/initrd/bin/"
libs=$(ldd /usr/bin/tar | awk '$2 == "=>" && $3 ~ /^\// {print $3} $1 ~ /^\// {print $1}')
while read -r lib; do
  install -D -m 0755 "$lib" "$tmp/initrd$lib"
done <<<"$libs"
(
  cd "$tmp/initrd"
  find . -exec touch -d '@0' {} +
  find . -print0 | LC_ALL=C sort -z | cpio --null --quiet -o -H newc --owner=0:0 --reproducible > ../rootfs-initramfs
)
sudo install -m 0644 "$tmp/rootfs-initramfs" /usr/local/lib/opensbx/firecracker/rootfs-initramfs
