#!/usr/bin/env bash
# Publishes an unpackd release on the release server of the Lima e2e, for upgrade tests:
#
#   test/lima-release.sh VERSION [broken|tampered|prerelease]
#
# The server runs on unpack-edge at port 8790 (started here if it isn't running), laid out like GitHub's releases:
# /download/vVERSION/unpackd_linux_ARCH.tar.gz, the Flatcar sysext image unpack-VERSION-ARCH.raw (with mksquashfs) and
# checksums.txt, and /releases.json listing them. The machines' unpackd
# find it with --release-url, which test/e2e-lima.sh sets. VERSION is this checkout's unpackd, built with that version.
# A broken release's unpackd reports its version but never starts; a tampered one doesn't match its checksum; a
# pre-release is only listed, as such.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/.." && pwd)
V=${1:?usage: test/lima-release.sh VERSION [broken|tampered|prerelease]}
KIND=${2:-}
EDGE_VM=${EDGE_VM:-unpack-edge}
case "$(uname -m)" in arm64 | aarch64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
W=$(mktemp -d "${TMPDIR:-/tmp}/unpack-release.XXXXXX")
trap 'rm -rf "$W"' EXIT
mkdir -p "$W/bin" "$W/v$V"

if [ "$KIND" != prerelease ]; then
  if [ "$KIND" = broken ]; then
    printf '#!/bin/sh\n[ "$1" = version ] && { echo %s; exit 0; }\nexit 1\n' "$V" >"$W/bin/unpackd"
    chmod +x "$W/bin/unpackd"
  else
    (cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -trimpath \
      -ldflags "-X github.com/svnix-solutions/unpack/internal/version.version=$V" -o "$W/bin/unpackd" ./cmd/unpackd)
  fi
  tar -C "$W/bin" -czf "$W/v$V/unpackd_linux_$ARCH.tar.gz" unpackd
  if [ -z "$KIND" ] && command -v mksquashfs >/dev/null; then
    (cd "$W/v$V" && "$REPO/flatcar/build-sysext.sh" "$W/bin/unpackd" "$V" "$ARCH" >/dev/null)
  fi
  if [ "$KIND" = tampered ]; then
    echo "$(printf '0%.0s' $(seq 64))  unpackd_linux_$ARCH.tar.gz" >"$W/v$V/checksums.txt"
  else
    (cd "$W/v$V" && shasum -a 256 unpackd_linux_"$ARCH".tar.gz unpack-*.raw >checksums.txt 2>/dev/null ||
      shasum -a 256 "unpackd_linux_$ARCH.tar.gz" >checksums.txt)
  fi
fi
tar -C "$W" -czf "$W/release.tgz" "v$V"
limactl copy "$W/release.tgz" "$EDGE_VM:/tmp/release-$V.tgz"
limactl shell --workdir / "$EDGE_VM" bash -c "mkdir -p /tmp/releases/download &&
  tar -xzf /tmp/release-$V.tgz -C /tmp/releases/download && rm /tmp/release-$V.tgz &&
  python3 -I - '$V' '$KIND' <<'PY'
import json, os, sys, datetime
v, kind = sys.argv[1], sys.argv[2]
path = '/tmp/releases/releases.json'
rels = json.load(open(path)) if os.path.exists(path) else []
rels = [r for r in rels if r['tag_name'] != 'v' + v]
now = datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')
rels.insert(0, {'tag_name': 'v' + v, 'prerelease': kind == 'prerelease', 'published_at': now,
                'html_url': 'https://example.com/releases/v' + v})
json.dump(rels, open(path + '.tmp', 'w'))
os.rename(path + '.tmp', path)
PY
  # A transient unit, as a process started from this shell ends with it.
  systemctl is-active --quiet unpack-e2e-releases ||
    sudo systemd-run --unit unpack-e2e-releases --collect --quiet python3 -m http.server 8790 --directory /tmp/releases
  for _ in \$(seq 20); do curl -fsS -o /dev/null http://127.0.0.1:8790/releases.json 2>/dev/null && exit 0; sleep 0.5; done
  echo 'the release server on port 8790 did not start' >&2; exit 1"
echo "Published unpackd $V${KIND:+ ($KIND)} on $EDGE_VM:8790"
