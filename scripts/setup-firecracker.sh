#!/usr/bin/env bash
# Provision a dedicated Linux KVM host. Run as the OpenSBX operator from
# the repository root, with sudo access for installation only.
set -euo pipefail
[[ $(uname -s) == Linux && -c /dev/kvm && -f /sys/fs/cgroup/cgroup.controllers ]] ||
  { echo 'Linux with KVM and cgroup v2 is required' >&2; exit 1; }
arch=$(uname -m)
case "$arch" in
  aarch64)
    release_hash=2a6130ff0338901ff9d7fbd73ce046c6b1c6123889dc84a34d678aa53bd0c0c2
    kernel_hash=e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591 ;;
  x86_64)
    release_hash=1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd
    kernel_hash=e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2 ;;
  *) echo "Unsupported architecture: $arch" >&2; exit 1 ;;
esac
for tool in cpio busybox setfacl curl sudo sha256sum mke2fs ip slirp4netns nft nsenter unshare tar ldd; do
  command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
if ldd "$(command -v busybox)" &>/dev/null; then
  echo "Use busybox-static for the initramfs" >&2
  exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
source_dir=$PWD
version=v1.18.0
release="release-$version-$arch"
mkdir -p "$tmp"/initrd/{bin,dev,proc,sys,rootfs,run,tmp}
if [[ -f go.mod ]]; then
  CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$tmp/host" ./cmd/fchost
  CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$tmp/initrd/init" ./cmd/guest
else
  install -m 0755 opensbx-fchost "$tmp/host"
  install -m 0755 opensbx-guest "$tmp/initrd/init"
fi
cp "$(command -v busybox)" "$tmp/initrd/bin/busybox"
(
  cd "$tmp/initrd"
  find . -exec touch -d '@0' {} +
  find . -print0 | LC_ALL=C sort -z | cpio --null --quiet -o -H newc --owner=0:0 --reproducible > ../initramfs
)
cd "$tmp"
curl -fsSL --retry 3 -o release.tgz "https://github.com/firecracker-microvm/firecracker/releases/download/$version/firecracker-$version-$arch.tgz"
curl -fsSL --retry 3 -o kernel "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/$arch/vmlinux-6.1.155"
printf '%s  release.tgz\n%s  kernel\n' "$release_hash" "$kernel_hash" | sha256sum -c -
tar -xzf release.tgz "$release/firecracker-$version-$arch" "$release/jailer-$version-$arch"
dir=/usr/local/lib/opensbx/firecracker
sudo install -d -m 0755 "$dir" /srv/opensbx
sudo install -d -m 0711 /srv/opensbx/firecracker
sudo install -d -m 0700 /srv/opensbx/uids
for tool in firecracker jailer; do
  sudo install -m 0755 "$release/$tool-$version-$arch" "$dir/$tool"
done
sudo install -m 0755 host "$dir/host"
sudo install -m 0644 kernel initramfs "$dir/"
bash "$source_dir/internal/firecracker/rootfs/setup.sh"
sudo "$dir/host" check '{}'
if [[ ! -r /dev/kvm || ! -w /dev/kvm ]]; then
  echo "Grant the OpenSBX operator KVM access for offline disk conversion and start a new login session." >&2
  exit 1
fi
echo "Installed Firecracker $version for $arch. Run opensbx doctor --runtime firecracker as the configured operator."
