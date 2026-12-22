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
port_of() { case $1 in edge) echo 2221 ;; node) echo 2222 ;; pxe) echo 2223 ;; esac; }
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
    for r in edge node pxe; do [ -f "$W/vm-$r/qemu.pid" ] && kill "$(cat "$W/vm-$r/qemu.pid")" 2>/dev/null; done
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
    # TEST ONLY: install codes find the sysext image's checksum on this Mac's release server.
    s = s.replace("\n  links:\n", f"""
    - path: /etc/systemd/system/unpack.service.d/10-e2e.conf
      mode: 0644
      contents:
        inline: |
          [Service]
          ExecStart=
          ExecStart=/usr/bin/unpackd --release-url http://10.0.2.2:{port}

  links:
""", 1)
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

echo "== 10. Install a bare machine by netboot, with an install code"
# fc-pxe netboots Flatcar's PXE image the way the cluster's /boot/ipxe script says, and its installer installs to a
# disk; the machine then joins with the code's key. fc-pxe takes fc-node's place on the private link (fc-node is
# shut down) at 192.168.200.3. TEST ONLY: the live system gets the link's address, the boot hostname and the test
# CA through additions to the installer's config; the installed one gets the link's address through the code's
# --merge-ignition.
BOOT=boot.fc.test
PXE=$CACHE/pxe-$FLATCAR_VERSION
mkdir -p "$PXE" "$W/www/download/v$VERSION"
for f in flatcar_production_pxe.vmlinuz flatcar_production_pxe_image.cpio.gz; do
  [ -s "$PXE/$f" ] || curl -fsSL -o "$PXE/$f" "$B/$f" || { echo "download $f failed"; exit 1; }
done
cp "$W/www/unpack-$VERSION-arm64.raw" "$W/www/download/v$VERSION/"
(cd "$W/www/download/v$VERSION" && shasum -a 256 "unpack-$VERSION-arm64.raw" >checksums.txt)

# A test CA and a certificate for the boot hostname, uploaded to the cluster's Caddy.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=unpack-e2e-ca -keyout "$W/ca.key" -out "$W/ca.pem" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=$BOOT" -keyout "$W/boot.key" -out "$W/boot.csr" 2>/dev/null
printf 'subjectAltName=DNS:%s\n' "$BOOT" >"$W/boot.ext"
openssl x509 -req -in "$W/boot.csr" -CA "$W/ca.pem" -CAkey "$W/ca.key" -CAcreateserial -days 2 -extfile "$W/boot.ext" \
  -out "$W/boot.crt" 2>/dev/null
# Pulling Caddy from ghcr.io sometimes has its connection reset: try up to three times.
boot_setup() {
  vssh edge 'sudo systemctl start unpack-join-server' && echo y | "$U" caddy deploy && "$U" caddy cert add boot --cert "$W/boot.crt" --key "$W/boot.key" && "$U" hook host "$BOOT"
}
for _ in 1 2 3; do boot_setup >>"$W/boot-setup.log" 2>&1 && break; sleep 10; done
check "join service, Caddy, the boot certificate and the hook hostname" test $? = 0
# boot_status PATH: the HTTP status of a boot file, through edge's Caddy, trusting only the test CA.
boot_status() { vssh edge "curl -s --cacert /dev/stdin --resolve $BOOT:443:127.0.0.1 -o /dev/null -w '%{http_code}' 'https://$BOOT$1'" <"$W/ca.pem"; }
boot_ok() { [ "$(boot_status /boot/installer.ign)" = 200 ]; }
check "edge serves the boot files, with the uploaded certificate" wait_for 180 boot_ok

# The installer's config, as the cluster serves it, plus the test-only additions.
vssh edge "curl -fsS --cacert /dev/stdin --resolve $BOOT:443:127.0.0.1 https://$BOOT/boot/installer.ign" <"$W/ca.pem" >"$W/installer.ign"
python3 - "$W" "$BOOT" <<'PY'
import base64, json, pathlib, sys
w, boot = pathlib.Path(sys.argv[1]), sys.argv[2]
c = json.loads((w / "installer.ign").read_text())
def data(s): return "data:;base64," + base64.b64encode(s.encode()).decode()
link = "[Match]\nMACAddress=52:54:00:00:c8:02\n[Network]\nAddress=192.168.200.3/24\n"
c["storage"]["files"] += [
    {"path": "/etc/systemd/network/10-link.network", "mode": 0o644, "contents": {"source": data(link)}},
    {"path": "/etc/hosts", "mode": 0o644, "overwrite": True,
     "contents": {"source": data(f"127.0.0.1 localhost\n192.168.200.1 {boot}\n")}},
    {"path": "/etc/e2e-ca.pem", "mode": 0o644, "contents": {"source": data((w / "ca.pem").read_text())}},
]
c["systemd"]["units"][0]["dropins"] = [{"name": "10-e2e.conf", "contents":
    "[Service]\nExecStartPre=/bin/sh -c 'cat /etc/ssl/certs/ca-certificates.crt /etc/e2e-ca.pem >/run/e2e-ca.pem'\n"
    "Environment=CURL_CA_BUNDLE=/run/e2e-ca.pem\n"}]
(w / "www" / "installer-e2e.ign").write_text(json.dumps(c))
(w / "link3.ign").write_text(json.dumps({"ignition": {"version": "3.3.0"}, "storage": {"files": [
    {"path": "/etc/systemd/network/10-link.network", "mode": 0o644,
     "contents": {"source": data(link)}}]}}))
PY

# kernel_args CODE: the arm64 kernel line of /boot/ipxe for CODE; its kernel must be the one cached here. Ignition
# reads the test's installer config from this Mac, and the serial console is the only one. The live image comes
# from the stable channel's current release, as iPXE would fetch it; FLATCAR_VERSION picks the one cached here.
kernel_args() {
  vssh edge "curl -fsS --cacert /dev/stdin --resolve $BOOT:443:127.0.0.1 'https://$BOOT/boot/ipxe?code=$1'" <"$W/ca.pem" >"$W/ipxe-$1"
  awk '/^:arm64/ {f = 1} f && /^kernel / {print; exit}' "$W/ipxe-$1" >"$W/kernel-$1"
  grep -q "^kernel https://stable.release.flatcar-linux.net/arm64-usr/current/flatcar_production_pxe.vmlinuz " \
    "$W/kernel-$1" || return 1
  # initrd= names the file iPXE loaded; QEMU passes the initrd itself.
  cut -d' ' -f3- "$W/kernel-$1" | sed -E "s|ignition.config.url=[^ ]+|ignition.config.url=http://10.0.2.2:$HTTP_PORT/installer-e2e.ign|
    s| console=tty0||; s|initrd=[^ ]+ ||"
}
# pxe_start KERNEL_ARGS|disk: netboot with the args, or boot the disk, on fc-node's place on the private link.
pxe_start() {
  local boot=(-drive if=none,id=blk,file="$W/vm-pxe/disk.qcow2",format=qcow2 -device virtio-blk-pci,drive=blk,bootindex=1)
  dd if=/dev/zero of="$W/vm-pxe/efi_vars.fd" bs=1m count=64 2>/dev/null
  [ "$1" = disk ] || boot+=(-kernel "$PXE/flatcar_production_pxe.vmlinuz" -initrd "$PXE/flatcar_production_pxe_image.cpio.gz"
    -append "$1" -no-reboot)
  : >"$W/vm-pxe/console.log"
  qemu-system-aarch64 -name fc-pxe -machine virt,accel=hvf,highmem=on -cpu host -smp 2 -m 4096 \
    -drive if=pflash,unit=0,file="$FIRMWARE",format=raw,readonly=on \
    -drive if=pflash,unit=1,file="$W/vm-pxe/efi_vars.fd",format=raw "${boot[@]}" \
    -netdev user,id=eth0,hostfwd=tcp:127.0.0.1:2223-:22 -device virtio-net-pci,netdev=eth0 \
    -netdev dgram,id=eth1,local.type=inet,local.host=127.0.0.1,local.port=12002,remote.type=inet,remote.host=127.0.0.1,remote.port=12001 \
    -device virtio-net-pci,netdev=eth1,mac=52:54:00:00:c8:02 \
    -object rng-random,filename=/dev/urandom,id=rng0 -device virtio-rng-pci,rng=rng0 \
    -display none -serial file:"$W/vm-pxe/console.log" -daemonize -pidfile "$W/vm-pxe/qemu.pid"
}
pxe_stop() { kill "$(cat "$W/vm-pxe/qemu.pid")" 2>/dev/null; sleep 2; }
pxe_running() { kill -0 "$(cat "$W/vm-pxe/qemu.pid" 2>/dev/null)" 2>/dev/null; }
console_has() { grep -q "$1" "$W/vm-pxe/console.log"; }
codes_ls() { "$U" machine code ls 2>/dev/null; }

kill "$(cat "$W/vm-node/qemu.pid")" 2>/dev/null
sleep 3
mkdir -p "$W/vm-pxe"
# The disk starts with Flatcar's partitions on it, so it isn't empty.
qemu-img create -q -f qcow2 -b "$CACHE/flatcar_production_qemu_uefi_image.img" -F qcow2 "$W/vm-pxe/disk.qcow2" 20G
code_opts=(--name fc-pxe-1 --join-url https://192.168.200.1:8443 --disk /dev/vda --ssh-key "$W/id_ed25519.pub"
  --merge-ignition "$W/link3.ign" --cluster fc-e2e)
code1=$("$U" machine code create "${code_opts[@]}" 2>"$W/code1.err" | sed -n 's/^Install code: //p')
check "an install code that names the disk, without wiping ($code1)" test -n "$code1"
args=$(kernel_args "$code1")
check "/boot/ipxe boots Flatcar's PXE image with the code" grep -q "unpack.code=$code1" <<<"$args"
echo "$args" >"$W/args1"
pxe_start "$args"
check "the installer refuses the disk that isn't empty" wait_for 600 console_has "/dev/vda isn't empty, and the code doesn't allow wiping it"
check "and reports it to the cluster" wait_for 60 sh -c "'$U' machine code ls 2>/dev/null | grep fc-pxe-1 | grep -q 'failed: /dev/vda isn.t empty'"
pxe_stop

code2=$("$U" machine code create "${code_opts[@]}" --wipe 2>"$W/code2.err" | sed -n 's/^Install code: //p')
check "an install code that may wipe the disk ($code2)" test -n "$code2"
pxe_start "$(kernel_args "$code2")"
check "the installer installs Flatcar and restarts" wait_for 1500 sh -c "! kill -0 \$(cat '$W/vm-pxe/qemu.pid') 2>/dev/null"
check "after printing that it's installed" console_has "Installed. The machine restarts"
check "the cluster heard it installed" sh -c "'$U' machine code ls 2>/dev/null | grep -q 'installed: installed Flatcar stable to /dev/vda'"
pxe_start disk
check "fc-pxe boots from its disk and accepts the code's SSH key" wait_for 300 vssh pxe true
check "fc-pxe has the merged config's address" vssh pxe 'ip -4 addr | grep -q 192.168.200.3/24'
check "fc-pxe joins by itself" wait_for 300 vssh pxe 'journalctl -u unpack-join -o cat | grep -q "Node is ready"'
check "unpackd is the cluster's version, from the sysext" vssh pxe "systemd-sysext list | grep -q unpack &&
  test \"\$(unpackd version -o '{{.Version}}' 2>/dev/null)\" = $VERSION"
check "fc-pxe-1 is Up in the cluster" wait_for 300 sh -c "'$U' machine ls 2>/dev/null | grep -q 'fc-pxe-1 *Up'"
codes_ls >"$W/codes.txt"
check "code ls: the second code joined fc-pxe-1" sh -c "grep joined '$W/codes.txt' | grep -q fc-pxe-1"
status=$(boot_status "/boot/config?arch=arm64&code=$code2")
check "a used code is refused (got HTTP $status)" test "$status" = 410
echo "== 11. Install a bare machine from the USB installer image, typing the code"
# The full installer image boots from a USB stick with UEFI, on fc-pxe's place again. Its menu boots the serial
# console entry (--serial), and the code and answers are typed there. TEST ONLY: --installer-config points the
# installer at the test's config, with the link's address, the boot hostname and the test CA.
pxe_stop
"$U" machine rm fc-pxe-1 -y --no-reset >"$W/rm-pxe.log" 2>&1
check "fc-pxe-1 is removed from the cluster" sh -c "! '$U' machine ls 2>/dev/null | grep -q fc-pxe-1"
"$U" machine installer-image --arch arm64 --serial --cluster fc-e2e --cache-dir "$CACHE/installer" -o "$W/usb.img" \
  --installer-config "http://10.0.2.2:$HTTP_PORT/installer-e2e.ign" >"$W/usb-image.log" 2>&1
check "installer-image writes the full image" grep -q "^Wrote .*usb.img (.* MB): full installer image for arm64, Flatcar " "$W/usb-image.log"
"$U" machine installer-image --arch arm64 --kind net --cache-dir "$CACHE/installer" -o "$W/usb-net.img" \
  >"$W/usb-net-image.log" 2>&1
check "installer-image writes the net image" grep -q "^Wrote .*usb-net.img (8 MB): net installer image for arm64, iPXE, booting https://$BOOT/boot/ipxe" "$W/usb-net-image.log"

# usb_start IMAGE: boot fc-pxe from IMAGE as a USB stick, with a disk that isn't empty. The serial console is a
# pair of FIFOs: what's written to ser.in is typed, and ser.out is copied to console.log.
usb_start() {
  rm -f "$W/vm-pxe/ser.in" "$W/vm-pxe/ser.out" && mkfifo "$W/vm-pxe/ser.in" "$W/vm-pxe/ser.out"
  qemu-img create -q -f qcow2 -b "$CACHE/flatcar_production_qemu_uefi_image.img" -F qcow2 "$W/vm-pxe/disk.qcow2" 20G
  dd if=/dev/zero of="$W/vm-pxe/efi_vars.fd" bs=1m count=64 2>/dev/null
  : >"$W/vm-pxe/console.log"
  cat "$W/vm-pxe/ser.out" >>"$W/vm-pxe/console.log" &
  qemu-system-aarch64 -name fc-pxe -machine virt,accel=hvf,highmem=on -cpu host -smp 2 -m 4096 \
    -drive if=pflash,unit=0,file="$FIRMWARE",format=raw,readonly=on \
    -drive if=pflash,unit=1,file="$W/vm-pxe/efi_vars.fd",format=raw \
    -device qemu-xhci -drive if=none,id=usb,file="$1",format=raw,snapshot=on -device usb-storage,drive=usb,bootindex=0 \
    -drive if=none,id=blk,file="$W/vm-pxe/disk.qcow2",format=qcow2 -device virtio-blk-pci,drive=blk,bootindex=1 \
    -netdev user,id=eth0,hostfwd=tcp:127.0.0.1:2223-:22 -device virtio-net-pci,netdev=eth0 \
    -netdev dgram,id=eth1,local.type=inet,local.host=127.0.0.1,local.port=12002,remote.type=inet,remote.host=127.0.0.1,remote.port=12001 \
    -device virtio-net-pci,netdev=eth1,mac=52:54:00:00:c8:02 \
    -object rng-random,filename=/dev/urandom,id=rng0 -device virtio-rng-pci,rng=rng0 \
    -display none -serial pipe:"$W/vm-pxe/ser" -no-reboot -daemonize -pidfile "$W/vm-pxe/qemu.pid"
}
type_line() { printf '%s\r' "$1" >"$W/vm-pxe/ser.in"; }

usb_start "$W/usb-net.img"
check "the net image's iPXE loads the cluster's /boot/ipxe" wait_for 120 console_has "https://$BOOT/boot/ipxe\.\.\."
pxe_stop

code3=$("$U" machine code create --name fc-usb-1 --join-url https://192.168.200.1:8443 --ssh-key "$W/id_ed25519.pub" \
  --merge-ignition "$W/link3.ign" --cluster fc-e2e 2>"$W/code3.err" | sed -n 's/^Install code: //p')
check "an install code without a disk ($code3)" test -n "$code3"
usb_start "$W/usb.img"
check "systemd-boot shows the installer's menu" wait_for 120 console_has "Install Flatcar and join the cluster fc-e2e (serial console)"
check "the installer asks for the code on the serial console" wait_for 600 console_has "Install code (from"
type_line "$(tr 'A-Z' 'a-z' <<<"$code3" | tr -d -)"
check "and shows the cluster and name the code is for" wait_for 120 console_has "This machine will join the cluster: fc-e2e, as fc-usb-1"
wait_for 30 console_has "Is that the right cluster" && type_line y
check "it lists the disks" wait_for 60 console_has "Install to which disk"
check "the disk with data is marked, and the stick isn't offered" sh -c "grep -a -q '[0-9]) /dev/vda .*HAS DATA' \
  '$W/vm-pxe/console.log' && ! grep -a -q ') /dev/sda' '$W/vm-pxe/console.log'"
type_line "$(grep -a -o '[0-9]*) /dev/vda' "$W/vm-pxe/console.log" | head -1 | cut -d')' -f1)"
check "it asks to type wipe for the disk with data" wait_for 30 console_has "Type wipe to erase it"
type_line wipe
check "the installer installs Flatcar and restarts" wait_for 1500 sh -c "! kill -0 \$(cat '$W/vm-pxe/qemu.pid') 2>/dev/null"
check "after printing that it's installed" console_has "Installed. The machine restarts"
pxe_start disk
check "the machine boots from its disk" wait_for 300 vssh pxe true
check "fc-usb-1 joins and is Up in the cluster" wait_for 600 sh -c "'$U' machine ls 2>/dev/null | grep -q 'fc-usb-1 *Up'"
check "code ls: the code joined fc-usb-1" sh -c "'$U' machine code ls 2>/dev/null | grep joined | grep -q fc-usb-1"

echo "== 12. Upgrade unpackd on Flatcar, through its system extension"
# fc-edge finds releases on this Mac's release server (its --release-url): 99.0.0 is this build, and 98.0.0's
# unpackd reports its version but never starts. Each is a sysext image with its checksum, as a release has.
(
  cd "$REPO" || exit 1
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
    -ldflags "-X github.com/svnix-solutions/unpack/internal/version.version=99.0.0" -o "$W/linux-99/unpackd" ./cmd/unpackd
) && mkdir -p "$W/linux-98" "$W/www/download/v99.0.0" "$W/www/download/v98.0.0" &&
  printf '#!/bin/sh\n[ "$1" = version ] && { echo 98.0.0; exit 0; }\nexit 1\n' >"$W/linux-98/unpackd" &&
  chmod +x "$W/linux-98/unpackd" &&
  for v in 99 98; do
    (cd "$W/www/download/v$v.0.0" && "$REPO/flatcar/build-sysext.sh" "$W/linux-$v/unpackd" "$v.0.0" arm64 >/dev/null &&
      shasum -a 256 "unpack-$v.0.0-arm64.raw" >checksums.txt) || exit 1
  done &&
  printf '[{"tag_name": "v99.0.0", "published_at": "2026-12-21T12:00:00Z", "html_url": "https://example.com/v99.0.0"},
{"tag_name": "v98.0.0", "published_at": "2026-12-20T12:00:00Z", "html_url": "https://example.com/v98.0.0"}]\n' \
    >"$W/www/releases.json"
check "releases 99.0.0 and 98.0.0 (broken) on the release server" test -s "$W/www/download/v98.0.0/checksums.txt"
link() { vssh edge 'readlink /etc/extensions/unpack.raw'; }
containers=$(vssh edge 'docker ps -q --no-trunc | sort')

"$U" machine upgrade --check >"$W/upgrade-check.txt" 2>&1
check "--check: fc-edge, on Flatcar, can upgrade to 99.0.0 and 98.0.0" \
  sh -c "grep -E 'fc-edge ' '$W/upgrade-check.txt' | grep -q '99.0.0, 98.0.0' && ! grep -E 'fc-edge ' '$W/upgrade-check.txt' | grep -qi flatcar"

"$U" machine upgrade fc-edge --version 98.0.0 -y >"$W/upgrade-98.log" 2>&1
check "an unpackd that doesn't start is rolled back" \
  grep -q "the new unpackd didn't come up.*$VERSION is running again" "$W/upgrade-98.log"
check "the link points at the old image again, and unpackd is $VERSION" vssh edge \
  "[ \"\$(readlink /etc/extensions/unpack.raw)\" = /opt/extensions/unpack/unpack-$VERSION-arm64.raw ] &&
   [ \"\$(/usr/bin/unpackd version -o '{{.Version}}')\" = $VERSION ] && systemctl is-active -q unpack"

"$U" machine upgrade fc-edge -y >"$W/upgrade-99.log" 2>&1
check "fc-edge upgrades to the newest release, 99.0.0" grep -q "runs unpackd 99.0.0\." "$W/upgrade-99.log"
check "the link points at the new image; the old one is kept, the broken one removed" vssh edge \
  "[ \"\$(readlink /etc/extensions/unpack.raw)\" = /opt/extensions/unpack/unpack-99.0.0-arm64.raw ] &&
   test -f /opt/extensions/unpack/unpack-$VERSION-arm64.raw && ! test -e /opt/extensions/unpack/unpack-98.0.0-arm64.raw"
check "systemd-sysext merged it: /usr/bin/unpackd is 99.0.0" \
  vssh edge "[ \"\$(/usr/bin/unpackd version -o '{{.Version}}')\" = 99.0.0 ]"
check "fc-edge's containers kept running" sh -c "[ \"\$(ssh ${SSH_OPTS[*]} -p 2221 core@127.0.0.1 'docker ps -q --no-trunc | sort')\" = '$containers' ]"
check "fc-edge is Up on 99.0.0" wait_for 60 sh -c "'$U' machine ls 2>/dev/null | grep -E 'fc-edge ' | grep ' Up ' | grep -q 99.0.0"

boot=$(vssh edge 'cat /proc/sys/kernel/random/boot_id')
vssh edge 'sudo systemctl reboot' || true
sleep 15
check "fc-edge comes back from a reboot" wait_for 300 sh -c "[ \"\$(ssh ${SSH_OPTS[*]} -p 2221 core@127.0.0.1 cat /proc/sys/kernel/random/boot_id)\" != '$boot' ]"
check "after the reboot it still runs 99.0.0 from the new image" wait_for 180 sh -c \
  "'$U' machine ls 2>/dev/null | grep -E 'fc-edge ' | grep ' Up ' | grep -q 99.0.0"

echo
if [ $fails = 0 ]; then echo "ALL PASSED"; else echo "$fails FAILED, logs and VM consoles in $W"; fi
exit $fails
