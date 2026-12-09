#!/usr/bin/env bash
# Package unpackd as a Flatcar systemd-sysext image: build-sysext.sh UNPACKD VERSION ARCH
set -euo pipefail
binary=$1 out="$PWD/unpack-$2-$3.raw"
root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT
mkdir -p "$root/usr/bin"
install -m 0755 "$binary" "$root/usr/bin/unpackd"
mkdir -p "$root/usr/lib/extension-release.d"
# The suffix must match /etc/extensions/unpack.raw. _any is safe for a static binary.
echo "ID=_any" > "$root/usr/lib/extension-release.d/extension-release.unpack"
chmod 0755 "$root"
mksquashfs "$root" "$out" -all-root -noappend -quiet
