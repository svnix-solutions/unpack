#!/usr/bin/env bash
# End-to-end test of Flatcar nodes on two local QEMU VMs: test/e2e-flatcar.sh
#
# Needs an arm64 Mac (Apple Silicon) with: qemu, butane, squashfs (mksquashfs), go, python3.
#   brew install qemu butane squashfs go
#
# Builds unpackd and its Flatcar sysext image from this checkout, serves the image locally, and boots two
# Flatcar VMs from Ignition configs generated from flatcar/node.bu:
#   fc-edge  node.bu without the join agent, plus the join service; the cluster is created on it from this Mac
#            with "unpack machine init --no-install".
#   fc-node  node.bu as shipped; it must join by itself on first boot.
# Only the architecture, the download URL and a test-only private link between the VMs differ from node.bu.
#
# Set KEEP_VMS=1 to leave the VMs running; reach them with: ssh -p 2221 (edge) or 2222 (node) -i KEY core@127.0.0.1
# The Flatcar image is cached in out/flatcar-cache. Override the version with FLATCAR_VERSION (default: current).
set -uo pipefail
REPO=$(cd "$(dirname "$0")/.." && pwd)
W=$(mktemp -d "${TMPDIR:-/tmp}/unpack-e2e-flatcar.XXXXXX")
CACHE=$REPO/out/flatcar-cache
FLATCAR_VERSION=${FLATCAR_VERSION:-current}
HTTP_PORT=18000
# The version node.bu downloads. The image is built from this checkout but named for that version.
VERSION=$(sed -n 's|.*/releases/download/v[^/]*/unpack-\([0-9][^/]*\)-amd64\.raw$|\1|p' "$REPO/flatcar/node.bu")
[ -n "$VERSION" ] || { echo "Can't find the image version in flatcar/node.bu"; exit 1; }
FIRMWARE=${FIRMWARE:-$(brew --prefix 2>/dev/null)/share/qemu/edk2-aarch64-code.fd}
echo "Work dir: $W"

[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || { echo "Needs an arm64 Mac"; exit 1; }
for t in qemu-system-aarch64 qemu-img butane mksquashfs go python3; do
  command -v $t >/dev/null || { echo "Missing $t: brew install qemu butane squashfs go"; exit 1; }
done
[ -f "$FIRMWARE" ] || { echo "UEFI firmware not found at $FIRMWARE (set FIRMWARE)"; exit 1; }

fails=0
pass() { echo "PASS  $*"; }
fail() { echo "FAIL  $*"; fails=$((fails + 1)); }
check() {
  local name=$1
  shift
  if "$@"; then pass "$name"; else fail "$name"; fi
}

SSH_OPTS=(-q -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 -i "$W/id_ed25519")
port_of() { case $1 in edge) echo 2221 ;; node) echo 2222 ;; esac; }
vssh() {
  local role=$1
  shift
  ssh "${SSH_OPTS[@]}" -p "$(port_of "$role")" core@127.0.0.1 "$@"
}
wait_for() { # wait_for SECONDS CMD...: retry CMD every 5s
  local deadline=$(($(date +%s) + $1))
  shift
  until "$@" 2>/dev/null; do
    [ "$(date +%s)" -lt $deadline ] || return 1
    sleep 5
  done
}

# Flatcar's own arm64 UEFI build hangs under HVF, so QEMU's edk2 firmware is used.
vm_start() {
  local role=$1 n lport rport
  case $role in edge) n=1 lport=12001 rport=12002 ;; node) n=2 lport=12002 rport=12001 ;; esac
  mkdir -p "$W/vm-$role"
  qemu-img create -q -f qcow2 -b "$CACHE/flatcar_production_qemu_uefi_image.img" -F qcow2 "$W/vm-$role/disk.qcow2" 20G
  dd if=/dev/zero of="$W/vm-$role/efi_vars.fd" bs=1m count=64 2>/dev/null
  qemu-system-aarch64 -name "fc-$role" -machine virt,accel=hvf,highmem=on -cpu host -smp 2 -m 2048 \
    -drive if=pflash,unit=0,file="$FIRMWARE",format=raw,readonly=on \
    -drive if=pflash,unit=1,file="$W/vm-$role/efi_vars.fd",format=raw \
    -drive if=none,id=blk,file="$W/vm-$role/disk.qcow2",format=qcow2 -device virtio-blk-pci,drive=blk,bootindex=1 \
    -fw_cfg name=opt/org.flatcar-linux/config,file="$W/$role.ign" \
    -netdev user,id=eth0,hostfwd=tcp:127.0.0.1:"$(port_of "$role")"-:22 -device virtio-net-pci,netdev=eth0 \
    -netdev dgram,id=eth1,local.type=inet,local.host=127.0.0.1,local.port=$lport,remote.type=inet,remote.host=127.0.0.1,remote.port=$rport \
    -device virtio-net-pci,netdev=eth1,mac=52:54:00:00:c8:0$n \
    -object rng-random,filename=/dev/urandom,id=rng0 -device virtio-rng-pci,rng=rng0 \
    -display none -serial file:"$W/vm-$role/console.log" -daemonize -pidfile "$W/vm-$role/qemu.pid"
}
cleanup() {
  [ -n "${HTTP_PID:-}" ] && kill "$HTTP_PID" 2>/dev/null
  if [ "${KEEP_VMS:-}" != 1 ]; then
    for r in edge node; do [ -f "$W/vm-$r/qemu.pid" ] && kill "$(cat "$W/vm-$r/qemu.pid")" 2>/dev/null; done
  fi
}
trap cleanup EXIT

# gen ROLE [JOIN]: derive a Butane config from flatcar/node.bu, then an Ignition config.
gen() {
  python3 - "$REPO" "$W" "$(cat "$W/id_ed25519.pub")" "$SHA" "$HTTP_PORT" "$VERSION" "$@" <<'PY'
import re, sys, pathlib
repo, w, pubkey, sha, port, version, role = sys.argv[1:8]
join = sys.argv[8] if len(sys.argv) > 8 else None
s = pathlib.Path(repo, "flatcar/node.bu").read_text()
s = s.replace("ssh-ed25519 REPLACE_ME", pubkey.strip()).replace("sha256-REPLACE_ME", "sha256-" + sha)
s = re.sub(r"https://github\.com/\S+/unpack-" + re.escape(version) + r"-amd64\.raw", f"http://10.0.2.2:{port}/unpack-{version}-arm64.raw", s)
s = s.replace(f"unpack-{version}-amd64.raw", f"unpack-{version}-arm64.raw")
assert "amd64" not in s, "node.bu changed: update the replacements in test/e2e-flatcar.sh"
ip, mac = {"edge": ("192.168.200.1", "52:54:00:00:c8:01"), "node": ("192.168.200.2", "52:54:00:00:c8:02")}[role]
s = s.replace("\n  links:\n", f"""
    # TEST ONLY: static address on the private link between the two VMs.
    - path: /etc/systemd/network/10-link.network
      mode: 0644
      contents:
        inline: |
          [Match]
          MACAddress={mac}
          [Network]
          Address={ip}/24

  links:
""", 1)
if role == "node":
    s = s.replace("https://REPLACE_ME:8443#REPLACE_ME", join)
else:
    s = re.sub(r"\n    # Output of \"unpackd join key create\".*?inline: https://REPLACE_ME:8443#REPLACE_ME\n", "\n", s, flags=re.S)
    s = re.sub(r"\n    - name: unpack-join\.service\n.*\Z", "\n", s, flags=re.S)
    unit = pathlib.Path(repo, "scripts/unpack-join-server.service").read_text().replace("/usr/local/bin/", "/usr/bin/")
    s += "\n    - name: unpack-join-server.service\n      enabled: true\n      contents: |\n"
    s += "".join("        " + l + "\n" if l else "\n" for l in unit.splitlines())
    s += """
    - name: hostname-edge.service
      enabled: true
      contents: |
        [Service]
        Type=oneshot
        ExecStart=/usr/bin/hostnamectl set-hostname fc-edge
        [Install]
        WantedBy=multi-user.target
"""
assert "REPLACE_ME" not in s, "node.bu has a placeholder this test doesn't fill"
pathlib.Path(w, f"{role}.bu").write_text(s)
PY
  butane --strict "$W/$1.bu" >"$W/$1.ign"
}

echo "== 1. Build"
(
  cd "$REPO" || exit 1
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
    -ldflags "-X github.com/svnix-solutions/unpack/internal/version.version=$VERSION" -o "$W/linux/unpackd" ./cmd/unpackd &&
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$W/linux/unpack" ./cmd/unpack &&
    go build -o "$W/unpack" ./cmd/unpack
) || { echo "build failed"; exit 1; }
mkdir -p "$W/www" && (cd "$W/www" && "$REPO/flatcar/build-sysext.sh" "$W/linux/unpackd" "$VERSION" arm64 >/dev/null) ||
  { echo "sysext build failed"; exit 1; }
SHA=$(shasum -a 256 "$W/www/unpack-$VERSION-arm64.raw" | cut -d' ' -f1)
pass "built unpackd and unpack-$VERSION-arm64.raw"

echo "== 2. Flatcar image ($FLATCAR_VERSION)"
mkdir -p "$CACHE"
B=https://stable.release.flatcar-linux.net/arm64-usr/$FLATCAR_VERSION
if [ ! -f "$CACHE/flatcar_production_qemu_uefi_image.img" ] || [ "$FLATCAR_VERSION" != "$(cat "$CACHE/version" 2>/dev/null)" ]; then
  curl -fsSL -o "$CACHE/flatcar_production_qemu_uefi_image.img" "$B/flatcar_production_qemu_uefi_image.img" ||
    { echo "download failed"; exit 1; }
  echo "$FLATCAR_VERSION" >"$CACHE/version"
fi
pass "Flatcar image ready"

echo "== 3. Boot fc-edge"
ssh-keygen -q -t ed25519 -N '' -f "$W/id_ed25519"
(cd "$W/www" && exec python3 -m http.server $HTTP_PORT --bind 127.0.0.1 >"$W/http.log" 2>&1) &
HTTP_PID=$!
gen edge && vm_start edge
check "fc-edge boots and accepts SSH" wait_for 300 vssh edge true
check "fc-edge: unpack, docker and the join service are active" wait_for 180 vssh edge \
  'systemctl is-active -q unpack docker unpack-join-server'
check "fc-edge: unpackd comes from the sysext" vssh edge 'systemd-sysext list | grep -q unpack && test -x /usr/bin/unpackd'
check "fc-edge: core is in the unpack group" vssh edge 'id -nG core | grep -qw unpack'

echo "== 4. Create the cluster from this Mac"
mkdir -p "$W/bin"
printf '#!/bin/sh\nexec /usr/bin/ssh %s "$@"\n' "${SSH_OPTS[*]}" >"$W/bin/ssh" && chmod +x "$W/bin/ssh"
export PATH="$W/bin:$PATH" UNPACK_CONFIG="$W/unpack-config.yaml"
U=$W/unpack
init_edge() { "$U" machine init core@127.0.0.1:2221 -n fc-edge -i "$W/id_ed25519" --no-install --no-caddy --public-ip none -y; }
check "unpack machine init --no-install as core" eval 'init_edge >"$W/init.log" 2>&1'

echo "== 5. Boot fc-node with a join string"
JOIN=$(vssh edge 'sudo unpackd join key create --url https://192.168.200.1:8443 --name fc-node-1 --ttl 1h 2>/dev/null')
gen node "$JOIN" && vm_start node
check "fc-node boots and accepts SSH" wait_for 300 vssh node true
check "fc-node joins by itself and syncs" wait_for 300 vssh node 'journalctl -u unpack-join -o cat | grep -q "Node is ready"'
check "fc-node deletes its join file" vssh node 'test ! -e /etc/unpack/join'
check "cluster has 2 machines Up" wait_for 60 sh -c "'$U' machine ls 2>/dev/null | grep -c ' Up ' | grep -qx 2"
# Each VM also offers QEMU's NAT addresses (the same on both VMs) and this Mac's public IP as WireGuard endpoints.
# unpackd skips its own addresses and tries the others in turn until a handshake works. Wait for it to settle on
# the private link, or long requests between the machines are cut off when it moves to an address that doesn't work.
settled() { # settled ROLE PEER_IP
  vssh "$1" "sudo wg show unpack endpoints | grep -q '$2:51820' &&
    journalctl -u unpack -b -o cat | grep 'Peer status changed' | tail -1 | grep -q 'status=up'"
}
both_settled() { settled edge 192.168.200.2 && settled node 192.168.200.1; }
check "WireGuard settles on the private link" wait_for 300 both_settled

echo "== 6. Apps"
"$U" run -n hello --replicas 2 traefik/whoami >"$W/run.log" 2>&1
check "hello has a replica on each machine" sh -c "'$U' ps 2>/dev/null | awk '\$1==\"hello\" {print \$NF}' | sort -u | wc -l | grep -qx ' *2'"
check "DNS round-robin reaches both replicas" sh -c "for i in 1 2 3 4 5 6 7 8; do
  ssh ${SSH_OPTS[*]} -p 2221 core@127.0.0.1 'docker run --rm --network unpack --dns 10.210.0.1 busybox:1.37 \
    wget -qO- -T 3 http://hello.internal 2>/dev/null | grep ^Hostname'; done | sort -u | wc -l | grep -qx ' *2'"
scp "${SSH_OPTS[@]}" -P 2221 "$W/linux/unpack" "$W/id_ed25519" core@127.0.0.1:/home/core/ >/dev/null
check "image push into fc-node's containerd image store" vssh edge \
  'mv ~/id_ed25519 ~/.ssh/ && ssh-keyscan -q 192.168.200.2 >>~/.ssh/known_hosts 2>/dev/null &&
   docker pull -q alpine:3.20 >/dev/null && ./unpack --connect ssh://core@192.168.200.2 image push alpine:3.20 >/dev/null 2>&1'
check "the image is on fc-node" vssh node 'docker image inspect alpine:3.20 >/dev/null'

echo "== 7. Registry"
check "machine to remote machine allowed" vssh edge 'curl -fsS -m 5 -o /dev/null http://10.210.1.1:51500/v2/'
check "container to remote machine blocked" vssh edge '! docker run --rm --network unpack busybox:1.37 nc -w 3 10.210.1.1 51500 </dev/null'
check "container to own machine blocked" vssh node '! docker run --rm --network unpack busybox:1.37 nc -w 3 10.210.1.1 51500 </dev/null'

echo "== 8. Reboot fc-node"
boot=$(vssh node 'cat /proc/sys/kernel/random/boot_id')
vssh node 'sudo systemctl reboot' || true
sleep 15
check "fc-node comes back" wait_for 300 sh -c "[ \"\$(ssh ${SSH_OPTS[*]} -p 2222 core@127.0.0.1 cat /proc/sys/kernel/random/boot_id)\" != '$boot' ]"
check "after reboot: sysext merged and unpack active" wait_for 120 vssh node 'systemd-sysext list | grep -q unpack && systemctl is-active -q unpack'
check "after reboot: the join agent doesn't run again" vssh node \
  '[ "$(systemctl show -p ConditionResult --value unpack-join)" = no ]'
check "after reboot: fc-node is Up with its containers" wait_for 120 sh -c \
  "'$U' machine ls 2>/dev/null | grep -q 'fc-node-1 *Up' && '$U' ps 2>/dev/null | grep -q 'hello .*fc-node-1'"

echo "== 9. Join service"
key=${JOIN##*.}
code=$(vssh node "pub=\$(head -c32 /dev/urandom | od -An -tx1 | tr -d ' \n'); curl -sk -m 10 -o /dev/null -w '%{http_code}' \
  https://192.168.200.1:8443/v1/join -d '{\"key\":\"$key\",\"hostname\":\"rogue\",\"publicKey\":\"'\$pub'\",\"endpoints\":[\"192.0.2.9:51820\"]}'")
check "spent key refused (got HTTP $code)" test "$code" = 403
code=$(vssh node "curl -sk -m 10 -o /dev/null -w '%{http_code}' https://192.168.200.1:8443/v1/join -d '{\"key\":\"bogus\"}'")
check "bogus key refused (got HTTP $code)" test "$code" = 401
secs=$(vssh edge 's=$(date +%s); sudo systemctl stop unpack-join-server; echo $(( $(date +%s) - s ))')
result=$(vssh edge 'systemctl show -p Result --value unpack-join-server')
check "join service stops in ${secs}s (result: $result)" test "$secs" -lt 10 -a "$result" = success

echo
if [ $fails = 0 ]; then echo "ALL PASSED"; else echo "$fails FAILED, logs and VM consoles in $W"; fi
exit $fails
