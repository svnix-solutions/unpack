#!/usr/bin/env bash
# Full local test of Unpack on 3 Lima VMs (macOS or Linux host with Lima and Go): test/e2e-lima.sh
#
# Creates fresh VMs unpack-edge, unpack-node1 and unpack-node2 (deleting any old ones with those names), then:
# runs the join e2e test, the smoke test with the real daemon on unpack-edge, joins the two nodes through the
# real join service, deploys an app across all three, builds an image from a git repository served over ssh and
# reads files from it, snapshots a volume to S3 (RustFS) and SFTP and restores it, runs snapshot schedules (catching up after downtime),
# runs scheduled jobs from a Compose file, drains a machine and resumes it, sends alerts to a webhook and by email, stores secrets sealed with the cluster key and gives them to a service,
# gets certificates for Caddy from a test ACME CA (Pebble) with the cluster's TLS settings, builds Caddy with a DNS
# provider and gets a wildcard certificate through a DNS challenge against BIND, serves an uploaded certificate, and
# checks the registry lockdown, join keys and shutdown, and upgrades unpackd from a local release server, rolling back
# a release that doesn't start, and serves install codes and the boot files of Flatcar installs.
# Set KEEP_VMS=1 to leave the VMs running afterwards. Stop them with: limactl stop unpack-edge unpack-node1 unpack-node2
set -uo pipefail
REPO=$(cd "$(dirname "$0")/.." && pwd)
S=$(mktemp -d "${TMPDIR:-/tmp}/unpack-e2e.XXXXXX")
EDGE_VM=unpack-edge NODE_VMS="unpack-node1 unpack-node2"
VMS="$EDGE_VM $NODE_VMS"
case "$(uname -m)" in arm64 | aarch64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
echo "Logs: $S"

fails=0
pass() { echo "PASS  $*"; }
fail() { echo "FAIL  $*"; fails=$((fails + 1)); }
check() {
  local name=$1
  shift
  if "$@"; then pass "$name"; else fail "$name"; fi
}
sh_() {
  local vm=$1
  shift
  limactl shell --workdir / "$vm" bash -c "$*"
}

echo "== 0. Build linux/$ARCH binaries"
(cd "$REPO" && for c in unpack unpackd; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -trimpath \
    -ldflags "-X github.com/svnix-solutions/unpack/internal/version.version=0.0.0-e2e" -o "out/$ARCH/$c" "./cmd/$c" || exit 1
done) || { echo "build failed"; exit 1; }

echo "== 1. Fresh VMs"
for vm in $VMS; do limactl delete -f "$vm" >/dev/null 2>&1; done
for vm in $VMS; do
  limactl start --name="$vm" --network=lima:user-v2 --cpus=2 --memory=2 --disk=15 --tty=false \
    template:ubuntu-24.04 >"$S/lima-$vm.log" 2>&1 &
done
wait
# The Corrosion image is pulled ahead: on a fresh machine, pulling it during the daemon's first start can make
# that start time out. Downloads sometimes fail, so each machine gets three tries, and the run stops if one
# still isn't ready.
setup_vm() {
  for try in 1 2 3; do
    sh_ "$1" '{ command -v docker >/dev/null || curl -fsSL https://get.docker.com | sudo sh; } &&
      sudo apt-get install -y -qq wireguard-tools python3-pip bind9-dnsutils && sudo usermod -aG docker $USER &&
      sudo docker pull -q ghcr.io/unlabs-dev/corrosion:2026.6.15' >>"$S/setup-$1.log" 2>&1 && return 0
    echo "setting up $1 failed (try $try), see $S/setup-$1.log"
    sleep 10
  done
  return 1
}
for vm in $VMS; do setup_vm "$vm" & done
wait
for vm in $VMS; do
  sh_ "$vm" 'sudo docker image inspect ghcr.io/unlabs-dev/corrosion:2026.6.15 >/dev/null 2>&1' ||
    { echo "$vm isn't set up: Docker or the Corrosion image is missing"; exit 1; }
done
EDGE=$(sh_ $EDGE_VM "ip -4 -br addr show eth0 | awk '{print \$3}' | cut -d/ -f1")
echo "edge IP: $EDGE"
# Upgrades find releases on a server on the edge VM, which section 9 starts.
RELEASES="http://$EDGE:8790"

echo "== 2. Copy binaries and tests"
# The Caddy recipe for step 6j comes from a checkout of svnix-solutions/unpack-apps next to this repo, or UNPACK_APPS.
APPS=${UNPACK_APPS:-$REPO/../unpack-apps}
[ -f "$APPS/caddy/Dockerfile" ] || { echo "no Caddy recipe at $APPS/caddy: set UNPACK_APPS"; exit 1; }
mkdir -p "$S/apps" && cp -R "$APPS/caddy" "$S/apps/"
(cd "$REPO" && tar -czf "$S/testkit.tgz" test api/pb/*.proto api/pb/vendor scripts/unpack-join-server.service "out/$ARCH" \
  -C "$S" apps)
for vm in $VMS; do
  limactl copy "$S/testkit.tgz" "$vm:/tmp/testkit.tgz" &&
    sh_ "$vm" "rm -rf /tmp/unpack && mkdir -p /tmp/unpack && tar -xzf /tmp/testkit.tgz -C /tmp/unpack && ln -s $ARCH /tmp/unpack/out/bin"
done

echo "== 3. Join e2e test (simulated daemons), must exit by itself"
sh_ $EDGE_VM 'cd /tmp/unpack && pip install -q --break-system-packages grpcio grpcio-tools 2>/dev/null
  timeout 300 python3 test/join_e2e.py /tmp/unpack/out/bin/unpackd join' | tee "$S/e2e.log" | grep -E 'PASS|Error|assert'
check "join e2e: 12 scenarios pass and the script exits" test "$(grep -c ^PASS "$S/e2e.log")" = 12
check "join e2e: no join server left running" sh_ $EDGE_VM '! pgrep -f "^/tmp/unpack/out/bin/unpackd join serve" >/dev/null'

echo "== 4. Smoke test (real daemon, one machine)"
sh_ $EDGE_VM "cd /tmp/unpack && sg docker -c 'RELEASE_URL=$RELEASES bash test/smoke.sh /tmp/unpack/out/bin'" >"$S/smoke.log" 2>&1
check "smoke test: DNS, app and registry lockdown" grep -q "SMOKE OK" "$S/smoke.log"

echo "== 5. Join service and two real nodes"
sh_ $EDGE_VM "sudo cp /tmp/unpack/scripts/unpack-join-server.service /etc/systemd/system/ &&
  sudo systemctl daemon-reload && sudo systemctl enable --now unpack-join-server >/dev/null 2>&1 && sleep 2 &&
  sudo unpackd join key create --url https://$EDGE:8443 --name node-1 >/tmp/join-1 2>/dev/null &&
  sudo unpackd join key create --url https://$EDGE:8443 --ttl 1h >/tmp/join-2 2>/dev/null"
n=0
for vm in $NODE_VMS; do
  n=$((n + 1))
  limactl copy "$EDGE_VM:/tmp/join-$n" "$S/join-$n"
  limactl copy "$S/join-$n" "$vm:/tmp/join"
  sh_ "$vm" "sudo install /tmp/unpack/out/bin/unpack /tmp/unpack/out/bin/unpackd /usr/local/bin/
    sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin --user-group unpack
    sudo install -D -m 600 /tmp/join /etc/unpack/join
    sudo systemd-run --unit unpack -p Type=notify -p Restart=always /usr/local/bin/unpackd --release-url $RELEASES >/dev/null
    sudo timeout 300 unpackd join agent" >"$S/agent-$vm.log" 2>&1 &
done
wait
# Both nodes join at once, so a node can be ready before the other has joined: it sees 2 or 3 machines. The count of 3
# is checked once both agents are done.
for vm in $NODE_VMS; do
  check "$vm joins and syncs" grep -Eq "Node is ready\. cluster_machines=[23]\b" "$S/agent-$vm.log"
  check "$vm deletes its join file" sh_ "$vm" 'sudo test ! -e /etc/unpack/join'
done
sh_ $EDGE_VM 'unpack machine ls 2>/dev/null' | tee "$S/machines.txt"
check "cluster has 3 machines Up" test "$(grep -c ' Up ' "$S/machines.txt")" = 3
probe=${NODE_VMS##* }
# The socket is root's on the nodes. Root's pip would collide with Debian's packages, so they go in their own folder.
sh_ "$probe" "cd /tmp/unpack && pip install -q --target /tmp/pydeps grpcio grpcio-tools 2>/dev/null
  sudo PYTHONPATH=/tmp/pydeps timeout 120 python3 test/join_keys_api.py /run/unpack/api/uncloud.sock smoke-1 \
  https://$EDGE:8443" \
  >"$S/join-keys-api.log" 2>&1
check "join keys API through the proxy: 5 checks pass" test "$(grep -c ^PASS "$S/join-keys-api.log")" = 5

echo "== 6. App across nodes"
# Waits for the 3 replicas to be up, then asks until it has seen 3 hosts: 9 random picks miss one about 8% of the time.
sh_ $EDGE_VM 'unpack run -n hello --replicas 3 traefik/whoami >/dev/null 2>&1
  rm -f /tmp/rr-hosts
  for i in $(seq 30); do [ "$(unpack service inspect hello 2>/dev/null | grep -c " Up ")" -ge 3 ] && break; sleep 2; done
  for i in $(seq 30); do sudo docker run --rm --network unpack --dns 10.210.0.1 busybox:1.37 \
    wget -qO- -T 3 http://hello.internal 2>/dev/null | grep ^Hostname >>/tmp/rr-hosts
    [ "$(sort -u /tmp/rr-hosts | wc -l)" -ge 3 ] && break; done
  sort /tmp/rr-hosts | uniq -c; rm -f /tmp/rr-hosts' | tee "$S/rr.txt"
check "DNS round-robin reaches all 3 replicas" test "$(wc -l <"$S/rr.txt" | tr -d ' ')" = 3
check "image push to all nodes" sh_ $EDGE_VM 'sudo docker pull -q alpine:3.20 >/dev/null &&
  sg docker -c "unpack image push alpine:3.20" >/dev/null 2>&1'

# Two scoped projects, as when one app runs as several on a cluster: services <project>-<service> with x-unpack-scope.
# A container resolves a short name to its own project's service first, and full names still work across projects.
for p in sa sb; do
  sh_ $EDGE_VM "cat >/tmp/scope-$p.yaml <<YAML
services:
  $p-db:
    image: busybox:1.37
    command: [sleep, '86400']
    x-machines: [smoke-1]
    x-unpack-scope: {project: $p, service: db}
  $p-web:
    image: busybox:1.37
    command: [sleep, '86400']
    x-machines: [smoke-1]
    x-unpack-scope: {project: $p, service: web}
YAML
unpack deploy -f /tmp/scope-$p.yaml -y" >"$S/scope-$p.log" 2>&1
done
# ip_of SERVICE: the container's address on the cluster network. resolve SERVICE NAME: what NAME resolves to in it.
ip_of() { sh_ $EDGE_VM "sudo docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' \$(sudo docker ps -qf name=^$1-)"; }
resolve() { sh_ $EDGE_VM "sudo docker exec \$(sudo docker ps -qf name=^$1-) ping -c1 -W1 $2 2>&1 | sed -n 's/^PING [^ ]* (\([0-9.]*\)).*/\1/p'"; }
sa_db=$(ip_of sa-db) sb_db=$(ip_of sb-db)
check "scoped projects deploy ($sa_db, $sb_db)" sh -c "test -n '$sa_db' && test -n '$sb_db' && test '$sa_db' != '$sb_db'"
check "a scoped container resolves db to its own project's" test "$(resolve sa-web db)/$(resolve sb-web db)" = "$sa_db/$sb_db"
check "and other projects' services by their full names" test "$(resolve sa-web sb-db)" = "$sb_db"
check "an unscoped container doesn't resolve db" test -z "$(sh_ $EDGE_VM "sudo docker run --rm --network unpack \
  --dns 10.210.0.1 busybox:1.37 ping -c1 -W1 db 2>&1 | sed -n 's/^PING [^ ]* (\([0-9.]*\)).*/\1/p'")"
sh_ $EDGE_VM 'for s in sa-db sa-web sb-db sb-web; do unpack rm $s; done' >/dev/null 2>&1

echo "== 6b. Builds from git"
# unpack-node1 serves a repository over ssh to a git-shell user that only accepts the deploy key. smoke-1 builds it
# and pushes the image to node-1, driven through the cluster API from the probe node.
NODE1_VM=${NODE_VMS%% *}
NODE1=$(sh_ "$NODE1_VM" "ip -4 -br addr show eth0 | awk '{print \$3}' | cut -d/ -f1")
sh_ "$probe" 'rm -f /tmp/deploy /tmp/other && ssh-keygen -q -t ed25519 -N "" -f /tmp/deploy &&
  ssh-keygen -q -t ed25519 -N "" -f /tmp/other'
limactl copy "$probe:/tmp/deploy.pub" "$S/deploy.pub" && limactl copy "$S/deploy.pub" "$NODE1_VM:/tmp/deploy.pub"
commits=$(sh_ "$NODE1_VM" 'set -e
  sudo useradd -m -s /usr/bin/git-shell gitsrv 2>/dev/null || true
  sudo install -d -o gitsrv -g gitsrv -m 700 ~gitsrv/.ssh
  sudo install -o gitsrv -g gitsrv -m 600 /tmp/deploy.pub ~gitsrv/.ssh/authorized_keys
  rm -rf /tmp/src && mkdir /tmp/src && cd /tmp/src && git init -q -b main
  git config user.email e2e@example.com && git config user.name e2e
  printf "FROM busybox:1.37\nCOPY msg.txt /msg.txt\nCMD [\"cat\", \"/msg.txt\"]\n" >Dockerfile
  echo "built by unpack v1" >msg.txt && git add . && git commit -qm v1 && git tag v1
  echo "built by unpack v2" >msg.txt && git commit -qam v2
  rm -rf /tmp/app.git && git clone -q --bare /tmp/src /tmp/app.git
  sudo rm -rf ~gitsrv/app.git && sudo mv /tmp/app.git ~gitsrv/ && sudo chown -R gitsrv: ~gitsrv/app.git
  git rev-parse HEAD v1 | tr "\n" " "')
sh_ "$probe" "cd /tmp/unpack && sudo PYTHONPATH=/tmp/pydeps timeout 900 python3 test/build_api.py \
  /run/unpack/api/uncloud.sock smoke-1 node-1 ssh://gitsrv@$NODE1/home/gitsrv/app.git /tmp/deploy /tmp/other $commits" \
  >"$S/build-api.log" 2>&1
check "build API through the proxy: 8 checks pass" test "$(grep -c ^PASS "$S/build-api.log")" = 8
check "built image runs on the machine it was pushed to" \
  sh_ "$NODE1_VM" 'sudo docker run --rm e2e/app:latest | grep -qx "built by unpack v2"'
v1=${commits#* }
check "built images stay on the building machine" sh_ $EDGE_VM "sudo docker run --rm e2e/app:latest | grep -qx 'built by unpack v2' &&
  sudo docker run --rm e2e/app:${v1:0:12} | grep -qx 'built by unpack v1'"
check "build checkouts are cleaned up" sh_ $EDGE_VM '! sudo ls /tmp | grep -q unpack-build-'

# 'unpack repo fetch' on the edge machine's CLI, cloning on node-1: trust the host key on first use, then pin it.
limactl copy "$probe:/tmp/deploy" "$S/deploy" && limactl copy "$S/deploy" "$EDGE_VM:/tmp/deploy"
app_url=ssh://gitsrv@$NODE1/home/gitsrv/app.git
sh_ $EDGE_VM "unpack repo fetch $app_url msg.txt --ref v1 -i /tmp/deploy -m node-1" >"$S/fetch-1.out" 2>"$S/fetch-1.err"
check "repo fetch prints a file at a tag" grep -qx "built by unpack v1" "$S/fetch-1.out"
check "and the commit and the server's host key" sh -c "grep -qx 'Commit: ${v1:0:40}' '$S/fetch-1.err' &&
  grep -q '^Host key: ' '$S/fetch-1.err'"
sed -n 's/^Host key: //p' "$S/fetch-1.err" >"$S/known_hosts"
limactl copy "$S/known_hosts" "$EDGE_VM:/tmp/known_hosts"
check "repo fetch writes files at the default branch with the pinned key" sh_ $EDGE_VM "rm -rf /tmp/fetched &&
  unpack repo fetch $app_url msg.txt Dockerfile -i /tmp/deploy --known-hosts /tmp/known_hosts -m node-1 -o /tmp/fetched &&
  grep -qx 'built by unpack v2' /tmp/fetched/msg.txt && grep -q busybox /tmp/fetched/Dockerfile"
bad_ref=refused
sh_ $EDGE_VM "unpack repo fetch $app_url msg.txt --ref nope -i /tmp/deploy -m node-1" >"$S/fetch-bad.txt" 2>&1 &&
  bad_ref=fetched
check "repo fetch refuses a ref the repository doesn't have" sh -c "test $bad_ref = refused &&
  grep -q 'no branch or tag named' '$S/fetch-bad.txt'"
check "fetch clones are cleaned up" sh_ "$NODE1_VM" '! sudo ls /tmp | grep -q unpack-fetch-'

echo "== 6c. Metrics"
# Every machine runs a hello replica from step 6. Takes about 2 minutes, to wait for a per-minute rollup.
sh_ "$probe" "cd /tmp/unpack && sudo PYTHONPATH=/tmp/pydeps timeout 300 python3 test/metrics_api.py \
  /run/unpack/api/uncloud.sock 3 hello" >"$S/metrics-api.log" 2>&1
check "metrics API through the proxy: 5 checks pass" test "$(grep -c ^PASS "$S/metrics-api.log")" = 5
check "each machine keeps its own metrics database" sh_ $EDGE_VM 'sudo test -s /var/lib/unpack/metrics.db'

echo "== 6d. Volume snapshots"
# RustFS on unpack-node1 stands in for S3. A service on node-1 writes to the volume; smoke-1 drives the CLI.
sh_ "$NODE1_VM" 'sudo docker rm -f e2e-s3 >/dev/null 2>&1
  sudo docker run -d --name e2e-s3 -p 9000:9000 -e RUSTFS_ACCESS_KEY=e2e -e RUSTFS_SECRET_KEY=e2e-secret-key \
    rustfs/rustfs:latest >/dev/null && sleep 5 &&
  sudo docker run --rm --network host -e AWS_ACCESS_KEY_ID=e2e -e AWS_SECRET_ACCESS_KEY=e2e-secret-key \
    -e AWS_DEFAULT_REGION=us-east-1 amazon/aws-cli --endpoint-url http://127.0.0.1:9000 s3 mb s3://snapshots' \
  >"$S/s3.log" 2>&1
sh_ $EDGE_VM "sudo apt-get install -y -qq age zstd >/dev/null 2>&1; rm -f /tmp/snapkey.txt
  unpack snapshot key generate -o /tmp/snapkey.txt && S3_SECRET_ACCESS_KEY=e2e-secret-key unpack snapshot target add s3 \
    --endpoint $NODE1:9000 --bucket snapshots --prefix e2e --access-key-id e2e --insecure &&
  unpack volume create snapvol -m node-1 &&
  unpack run -n snapper -v snapvol:/data busybox:1.37 -- sh -c \
    'seq 1 100000 >/data/numbers; mkdir -p /data/sub; echo hi >/data/sub/hi; chown -R 1234:1234 /data/sub; exec sleep 86400'
  sleep 3" >"$S/snapshot-setup.log" 2>&1
# quiet runs a command with its output in the snapshot log, so only the check's result is printed.
quiet() { "$@" >>"$S/snapshot.log" 2>&1; }
on_node1() { sh_ "$NODE1_VM" "sudo docker exec \$(sudo docker ps -qf name=snapper) sh -c '$1'"; }
snap_key() { sh_ $EDGE_VM 'unpack snapshot ls --target s3 snapvol 2>/dev/null' | awk '/snapvol/ {print $NF; exit}'; }
started() { sh_ "$NODE1_VM" 'sudo docker inspect -f "{{.State.StartedAt}}" $(sudo docker ps -qf name=snapper)'; }
before=$(started)
check "snapshot to S3 in stop mode" quiet sh_ $EDGE_VM 'unpack snapshot create snapvol --target s3 --mode stop'
check "stop mode restarted the service's container" test "$(started)" != "$before"
key=$(snap_key)
check "the snapshot is listed on the target ($key)" test -n "$key"
check "restore into a new volume on another machine" quiet sh_ $EDGE_VM "unpack snapshot restore snapcopy -m smoke-1 \
  --target s3 --key $key --identity /tmp/snapkey.txt"
check "the copy has the files, owners and modes" sh_ $EDGE_VM 'd=$(sudo docker volume inspect snapcopy -f "{{.Mountpoint}}")
  test "$(sudo tail -1 $d/numbers)" = 100000 && test "$(sudo stat -c %u:%g $d/sub/hi)" = 1234:1234'
on_node1 'echo changed >/data/numbers'
check "restore over the original" quiet sh_ $EDGE_VM "unpack snapshot restore snapvol --replace --target s3 --key $key \
  --identity /tmp/snapkey.txt"
check "the original is back, and its container runs" test "$(on_node1 'tail -1 /data/numbers')" = 100000
check "a wrong key fails and creates nothing" sh_ $EDGE_VM "age-keygen -o /tmp/otherkey.txt 2>/dev/null
  ! unpack snapshot restore snapbad -m smoke-1 --target s3 --key $key --identity /tmp/otherkey.txt 2>/dev/null &&
  ! sudo docker volume inspect snapbad >/dev/null 2>&1"
check "download, then restore by hand with age, zstd and tar" sh_ $EDGE_VM 'rm -f /tmp/snap.age; sudo rm -rf /tmp/byhand
  unpack snapshot create snapvol --mode live -o /tmp/snap.age 2>/dev/null && mkdir /tmp/byhand &&
  age -d -i /tmp/snapkey.txt /tmp/snap.age | zstd -dq | sudo tar -x -C /tmp/byhand &&
  test "$(tail -1 /tmp/byhand/numbers)" = 100000'
check "upload a file to restore" quiet sh_ $EDGE_VM 'unpack snapshot restore snapup -m node-1 -i /tmp/snap.age \
  --identity /tmp/snapkey.txt'
check "no temporary volumes are left" sh_ "$NODE1_VM" '! sudo docker volume ls -q | grep -q -- -restore-'

echo "== 6e. Alert channels"
# A webhook receiver, Mailpit (an SMTP server with an API) and a receiver standing in for Discord, Teams and Telegram,
# all on unpack-node1, get the alerts from here on. Telegram gets critical alerts only. Step 6f
# stops node-1's unpackd for three minutes, which the machine_down rule reports; step 6g checks the rest.
HOOK_SECRET=e2e-hook-secret
sh_ "$NODE1_VM" "sudo docker rm -f e2e-hook e2e-mail e2e-chat >/dev/null 2>&1
  sudo docker run -d --name e2e-hook -p 8099:8099 -v /tmp/unpack/test/alert_receiver.py:/r.py:ro python:3.13-alpine \
    python3 -u /r.py 8099 $HOOK_SECRET >/dev/null &&
  sudo docker run -d --name e2e-chat -p 8096:8096 -v /tmp/unpack/test/chat_receiver.py:/r.py:ro python:3.13-alpine \
    python3 -u /r.py 8096 >/dev/null &&
  sudo docker run -d --name e2e-mail -p 1025:1025 -p 8025:8025 axllent/mailpit:latest >/dev/null && sleep 5" \
  >"$S/alert-setup.log" 2>&1
hook_lines() { sh_ "$NODE1_VM" 'sudo docker logs e2e-hook 2>/dev/null'; }
# hook_count PATTERN counts the notifications whose JSON line matches PATTERN.
hook_count() { hook_lines | grep -c "$1"; }
chat_lines() { sh_ "$NODE1_VM" 'sudo docker logs e2e-chat 2>/dev/null'; }
# chat_count KIND PATTERN counts the notifications to KIND whose JSON line matches PATTERN.
chat_count() { chat_lines | grep "\"kind\": \"$1\"" | grep -c "$2"; }
mail_count() { sh_ "$NODE1_VM" 'curl -fsS http://127.0.0.1:8025/api/v1/messages' | python3 -c 'import json,sys; print(json.load(sys.stdin)["messages_count"])'; }
check "add a webhook channel: its test arrives, signed" sh_ $EDGE_VM "unpack alert channel add-webhook hook \
  --url http://$NODE1:8099/ --secret $HOOK_SECRET" >>"$S/alert-setup.log" 2>&1
check "the test notification arrived, signed" test "$(hook_count '"event": "test".*"signed": true')" = 1
check "add an email channel: its test arrives" sh_ $EDGE_VM "unpack alert channel add-email mail --host $NODE1 \
  --port 1025 --security none --from 'Unpack <unpack@e2e.test>' --to ops@e2e.test" >>"$S/alert-setup.log" 2>&1
check "the test email arrived" test "$(mail_count)" = 1
TG_TOKEN=123456:e2e-bot-token
check "add a Discord channel: its test arrives" sh_ $EDGE_VM "unpack alert channel add-discord discord \
  --url http://$NODE1:8096/api/webhooks/1/e2e" >>"$S/alert-setup.log" 2>&1
check "add a Teams channel: its test arrives" sh_ $EDGE_VM "unpack alert channel add-teams teams \
  --url 'http://$NODE1:8096/teams/invoke?sig=e2e'" >>"$S/alert-setup.log" 2>&1
check "add a Telegram channel, critical only: its test arrives" sh_ $EDGE_VM "unpack alert channel add-telegram \
  telegram --token $TG_TOKEN --chat -1001234567890 --api-url http://$NODE1:8096 --critical-only" >>"$S/alert-setup.log" 2>&1
check "the three tests arrived, each in its service's format" test "$(chat_lines | grep -c '"valid": true, "text": "Test notification')" = 3
sh_ $EDGE_VM "unpack alert channel add-telegram nochat --token $TG_TOKEN --chat -1 --api-url http://$NODE1:8096" \
  >"$S/alert-nochat.txt" 2>&1
check "a Telegram chat that doesn't exist: Telegram's error, without the token" sh -c "grep -q 'chat not found' \
  '$S/alert-nochat.txt' && ! grep -q '$TG_TOKEN' '$S/alert-nochat.txt'"
check "a channel that can't be reached isn't saved" sh_ $EDGE_VM "! unpack alert channel add-webhook nowhere \
  --url http://$NODE1:9/ >/dev/null 2>&1 && ! unpack alert channel ls | grep -q nowhere"
check "rules are on by default" sh_ $EDGE_VM 'test "$(unpack alert rules | grep -c " on ")" = 12'

echo "== 6f. SFTP targets and snapshot schedules"
# An SFTP server on unpack-node1 (linuxserver/openssh-server, built for amd64 and arm64; the user's home is /config). Schedules run every minute: node-1 takes
# snapvol to SFTP, smoke-1 takes snapcopy to S3. Takes about 8 minutes, for the minutes to pass.
sh_ "$NODE1_VM" 'sudo docker rm -f e2e-sftp >/dev/null 2>&1
  sudo docker run -d --name e2e-sftp -p 2222:2222 -e USER_NAME=e2e -e USER_PASSWORD=e2e-sftp-pass -e PASSWORD_ACCESS=true \
    lscr.io/linuxserver/openssh-server:latest >/dev/null && sleep 8' \
  >"$S/sftp.log" 2>&1
check "add an SFTP target: it connects and pins the host key" sh_ $EDGE_VM "SFTP_PASSWORD=e2e-sftp-pass unpack snapshot \
  target add-sftp box --host $NODE1 --port 2222 --user e2e --path upload/unpack 2>&1 | grep -q 'pinned: SHA256:'"
check "a wrong password isn't saved" sh_ $EDGE_VM "! SFTP_PASSWORD=wrong unpack snapshot target add-sftp bad --host $NODE1 \
  --port 2222 --user e2e >/dev/null 2>&1 && ! unpack snapshot target ls | grep -q '^ *bad '"
check "snapshot to SFTP" quiet sh_ $EDGE_VM 'unpack snapshot create snapvol --target box --mode live'
sftp_key=$(sh_ $EDGE_VM 'unpack snapshot ls --target box snapvol 2>/dev/null' | awk '/snapvol/ {print $NF; exit}')
check "the SFTP snapshot is listed ($sftp_key)" test -n "$sftp_key"
check "the file is on the SFTP server, with no partial file" sh_ "$NODE1_VM" "sudo docker exec e2e-sftp sh -c \
  'ls /config/upload/unpack/node-1/snapvol/ | grep -q tar.zst.age.json && ! ls -R /config/upload | grep -q part'"
check "restore from SFTP into a new volume" quiet sh_ $EDGE_VM "unpack snapshot restore snapsftp -m smoke-1 --target box \
  --key $sftp_key --identity /tmp/snapkey.txt"
check "the SFTP copy has the data" sh_ $EDGE_VM 'test "$(sudo tail -1 $(sudo docker volume inspect snapsftp \
  -f "{{.Mountpoint}}")/numbers)" = 100000'

runs_of() { sh_ $EDGE_VM "unpack snapshot runs $1 -n 50 2>/dev/null"; }
check "add a schedule to SFTP on node-1" quiet sh_ $EDGE_VM "unpack snapshot schedule add snapvol --target box \
  --cron '* * * * *' --tz Europe/Berlin --mode live --before 'snapper: sync'"
check "add a schedule to S3 on smoke-1" quiet sh_ $EDGE_VM "unpack snapshot schedule add snapcopy --target s3 \
  --cron '* * * * *' --mode stop"
check "a schedule with a bad cron is refused" sh_ $EDGE_VM "! unpack snapshot schedule add snapvol --target box \
  --cron 'every day' >/dev/null 2>&1"
check "schedules list their next run" sh_ $EDGE_VM 'test "$(unpack snapshot schedule ls | grep -c "Europe/Berlin\|UTC")" = 2'
check "a target a schedule uses can't be removed" sh_ $EDGE_VM '! unpack snapshot target rm box 2>/dev/null'
sleep 130
runs_of snapvol >"$S/runs-1.txt"
runs_of snapcopy >"$S/runs-2.txt"
check "node-1 ran its schedule to SFTP" grep -q 'succeeded .*snapvol .*node-1 .*box' "$S/runs-1.txt"
check "smoke-1 ran its schedule to S3" grep -q 'succeeded .*snapcopy .*smoke-1 .*s3' "$S/runs-2.txt"
check "the scheduled snapshots are on the targets" sh_ $EDGE_VM 'test "$(unpack snapshot ls --target box snapvol |
  grep -c snapvol)" -ge 2 && unpack snapshot ls --target s3 snapcopy | grep -q snapcopy'
check "a run's log shows the before command" sh_ $EDGE_VM 'unpack snapshot runs snapvol -n 1 --logs | grep -q "Running in snapper"'

# A second schedule of the same volume, due at the same minutes: one of the two is skipped each minute.
id3=$(sh_ $EDGE_VM "unpack snapshot schedule add snapvol --target s3 --cron '* * * * *' --mode live" | awk '/saved/ {print $2}')
sleep 70
check "an overlapping run is skipped and recorded" sh_ $EDGE_VM 'unpack snapshot runs snapvol -n 5 | grep -q "skipped .*already running"'
check "remove a schedule" quiet sh_ $EDGE_VM "unpack snapshot schedule rm $id3"

# node-1 is down for three minutes: the missed runs make one catch-up run when it's back.
sh_ "$NODE1_VM" 'sudo systemctl stop unpack'
down_at=$(date +%s)
sleep 180
sh_ "$NODE1_VM" "sudo systemctl reset-failed unpack 2>/dev/null
  sudo systemd-run --unit unpack -p Type=notify -p Restart=always /usr/local/bin/unpackd --release-url $RELEASES >/dev/null"
sleep 40
runs_of snapvol >"$S/runs-3.txt"
check "after the downtime, one catch-up run" test "$(grep -c 'catch-up' "$S/runs-3.txt")" = 1
check "the catch-up run succeeded" grep -q 'succeeded .*catch-up' "$S/runs-3.txt"
check "the run history survived the restart" test "$(grep -c 'succeeded' "$S/runs-3.txt")" -ge 3
echo "node-1 was down $(( $(date +%s) - down_at - 40 ))s" >>"$S/snapshot.log"
sh_ $EDGE_VM 'for id in $(unpack snapshot schedule ls | awk "NR>1 {print \$1}"); do unpack snapshot schedule rm $id; done' \
  >/dev/null 2>&1
check "with no schedules left, the target can be removed" quiet sh_ $EDGE_VM 'unpack snapshot target rm box'

echo "== 6g. Alerts"
hook_lines >"$S/hook-1.txt"
check "node-1 down: one machine_down alert, sent by another machine" test "$(grep -c '"event": "firing", "rule": "machine_down".*"machine": "node-1"' "$S/hook-1.txt")" = 1
check "node-1 back: one resolved machine_down" test "$(grep -c '"event": "resolved", "rule": "machine_down".*"machine": "node-1"' "$S/hook-1.txt")" = 1

# Every machine's root filesystem is over 1%: a disk warning from each machine, then resolved when the limit is back.
check "lower the disk limits" quiet sh_ $EDGE_VM 'unpack alert rules set disk warning=1 critical=99'
sleep 40
check "a disk alert from each of the 3 machines" test "$(hook_count '"event": "firing", "rule": "disk"')" -ge 3
check "raise the disk limits again" quiet sh_ $EDGE_VM 'unpack alert rules set disk warning=85 critical=95'
sleep 40
check "each disk alert resolved once" test "$(hook_count '"event": "resolved", "rule": "disk"')" = \
  "$(hook_count '"event": "firing", "rule": "disk"')"

# Three problems at once: a container that keeps exiting, a stopped service with 30-second rules, and a snapshot
# schedule whose before command fails.
check "run a service that keeps exiting" quiet sh_ $EDGE_VM "unpack run -n crashy busybox:1.37 -- sh -c 'sleep 12; exit 1'"
check "run a service, with its own 30-second rules" quiet sh_ $EDGE_VM 'unpack run -n alerty traefik/whoami &&
  unpack alert override service alerty container_down for=30s && unpack alert override service alerty service_degraded for=30s'
check "the override is listed" sh_ $EDGE_VM 'unpack alert override ls | grep -q "service alerty .*container_down"'
check "stop it" quiet sh_ $EDGE_VM 'unpack service stop alerty'
fail_id=$(sh_ $EDGE_VM "unpack snapshot schedule add snapvol --target s3 --cron '* * * * *' --mode live \
  --before 'snapper: false'" | awk '/saved/ {print $2}')
sleep 100
hook_lines >"$S/hook-2.txt"
check "crashy: a restart_loop alert" grep -q '"event": "firing", "rule": "restart_loop".*"service": "crashy"' "$S/hook-2.txt"
check "alerty: a container_down alert" grep -q '"event": "firing", "rule": "container_down".*"service": "alerty"' "$S/hook-2.txt"
check "alerty: service_degraded, critical with none running" \
  grep -q '"event": "firing", "rule": "service_degraded", "id": "service_degraded:alerty", "severity": "critical"' "$S/hook-2.txt"
check "the failed scheduled snapshot: an event" grep -q '"event": "firing", "rule": "snapshot_failed"' "$S/hook-2.txt"
check "emails were sent too" test "$(mail_count)" -ge 5
check "every webhook body is signed" test "$(grep -c '"signed": false' "$S/hook-2.txt")" = 0

sh_ $EDGE_VM "unpack snapshot schedule rm $fail_id; unpack service rm crashy; unpack service start alerty" \
  >>"$S/alert-setup.log" 2>&1
sleep 45
hook_lines >"$S/hook-3.txt"
check "alerty running again: container_down resolved" \
  grep -q '"event": "resolved", "rule": "container_down".*"service": "alerty"' "$S/hook-3.txt"
check "alerty running again: service_degraded resolved" \
  grep -q '"event": "resolved", "rule": "service_degraded".*"service": "alerty"' "$S/hook-3.txt"
check "crashy removed: its restart_loop resolved" grep -q '"event": "resolved", "rule": "restart_loop".*"service": "crashy"' "$S/hook-3.txt"
check "no alert fired twice" test -z "$(grep '"event": "firing"' "$S/hook-3.txt" | grep -v '"rule": "snapshot_failed"' |
  python3 -c 'import json,sys,collections; c=collections.Counter(json.loads(l)["id"] for l in sys.stdin); print(" ".join(k for k,v in c.items() if v>1))')"
sh_ $EDGE_VM 'unpack alert ls' >"$S/alert-ls.txt" 2>&1
check "alert ls shows them, with their deliveries" sh -c "grep 'resolved ' '$S/alert-ls.txt' | grep 'hook sent' |
  grep 'mail sent' | grep 'discord sent' | grep -q 'teams sent'"
chat_lines >"$S/chat.txt"
check "every Discord, Teams and Telegram body had its service's format" test "$(grep -c '"valid": false' "$S/chat.txt")" = 0
for kind in discord teams; do
  check "$kind: the alerts fired and resolved, as on the webhook" test "$(chat_count $kind '"text": "Resolved: ')" -ge \
    "$(grep -c '"event": "resolved"' "$S/hook-3.txt")"
done
check "telegram: critical alerts only" sh -c "test \"\$(grep '\"kind\": \"telegram\"' '$S/chat.txt' | grep -c 'Warning: ')\" = 0 &&
  grep '\"kind\": \"telegram\"' '$S/chat.txt' | grep -q 'Critical: '"
echo "== 6g (continued). Scheduled jobs"
# Three jobs from a Compose file: tick runs every minute on an image no machine has yet; slow outlasts its schedule and
# then its timeout, on node-1; broken fails, and only runs when asked. Takes 4 to 5 minutes.
until_ok() { local n=$1; shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 5; done; return 1; }
jobs_q() { sh_ $EDGE_VM "$1" 2>/dev/null; }
sh_ $EDGE_VM 'cat >/tmp/jobs.yaml <<"YAML"
services:
  tick:
    image: busybox:1.36
    command: ["sh", "-c", "echo tick from $$UNPACK_JOB"]
    x-schedule: "* * * * *"
  slow:
    image: busybox:1.37
    command: ["sleep", "600"]
    x-schedule: "* * * * *"
    x-timeout: 130s
    x-machines: node-1
  broken:
    image: busybox:1.37
    command: ["sh", "-c", "echo oops >&2; exit 3"]
    x-schedule: "@yearly"
    x-timezone: Europe/Berlin
YAML
cat >/tmp/clash.yaml <<"YAML"
services:
  alerty:
    image: busybox:1.37
    x-schedule: "@daily"
YAML'
# Without its colors: the plan styles the names.
sh_ $EDGE_VM 'unpack deploy -f /tmp/jobs.yaml -y' 2>&1 | sed 's/\x1b\[[0-9;]*m//g' >"$S/jobs-deploy.txt"
check "deploy plans the three jobs" test "$(grep -c 'create job' "$S/jobs-deploy.txt")" = 3
check "slow is on node-1, as x-machines says" grep -q 'create job slow on node-1' "$S/jobs-deploy.txt"
check "job ls lists them, with their next run" sh_ $EDGE_VM 'test "$(unpack job ls | grep -cE "^ *(tick|slow|broken) ")" = 3 &&
  unpack job ls | grep broken | grep -q "Europe/Berlin"'
check "deploying them again changes nothing" sh_ $EDGE_VM 'unpack deploy -f /tmp/jobs.yaml -y | grep -q "up to date"'
check "a job can't take a service's name" sh_ $EDGE_VM "unpack deploy -f /tmp/clash.yaml -y 2>&1 | grep -q \"'alerty' is a service\""
check "jobs aren't listed as services" sh_ $EDGE_VM '! unpack ls | grep -qE "^(tick|slow|broken) "'

check "run broken now" quiet sh_ $EDGE_VM 'unpack job run broken | grep -q "Run 1 of job broken started"'
check "its run failed with exit code 3" until_ok 12 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  jobs_q 'unpack job runs broken' | grep -E ' failed .* 3 ' | grep -q 'run by hand'"
check "its output is kept" sh_ $EDGE_VM 'unpack job logs broken 2>/dev/null | grep -qx oops'
check "it raised job_failed" until_ok 6 sh -c "$(declare -f sh_ hook_lines); NODE1_VM=$NODE1_VM
  hook_lines | grep '\"event\": \"firing\", \"rule\": \"job_failed\"' | grep -q 'Job broken on .* failed: exited with code 3'"
check "with its own override off, a failure doesn't alert" quiet sh_ $EDGE_VM 'unpack alert override service broken job_failed off &&
  unpack alert override ls | grep -q "service broken .*job_failed .*off" && unpack job run broken'
sleep 15
check "the run failed, without an alert" sh -c "test \"\$($(declare -f sh_ hook_lines); NODE1_VM=$NODE1_VM; hook_lines |
  grep -c 'Job broken on')\" = 1 && $(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM; test \"\$(jobs_q 'unpack job runs broken' |
  grep -c ' failed ')\" = 2"

check "tick pulled its image and ran" until_ok 30 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  jobs_q 'unpack job runs tick' | grep -q ' succeeded '"
check "tick's output names its job" sh_ $EDGE_VM 'unpack job logs tick | grep -qx "tick from tick"'
check "slow: two runs skipped while the first went on" until_ok 40 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  test \"\$(jobs_q 'unpack job runs slow' | grep -c ' skipped ')\" -ge 2"
check "slow: the first run timed out" until_ok 12 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  jobs_q 'unpack job runs slow' | grep -q 'timed out .*still running after 2m10s'"
hook_lines >"$S/hook-jobs.txt"
check "slow: job_failed for two skips in a row, and for the timeout" sh -c "grep '\"rule\": \"job_failed\"' '$S/hook-jobs.txt' |
  grep -q 'Job slow on node-1 was skipped twice' && grep '\"rule\": \"job_failed\"' '$S/hook-jobs.txt' |
  grep -q 'Job slow on node-1 timed out'"
check "slow: the next run starts on time" until_ok 15 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  jobs_q 'unpack job runs slow -n 1' | grep -q ' running '"
check "job stop stops it" quiet sh_ $EDGE_VM 'unpack job stop slow'
check "slow: the run is stopped" until_ok 6 sh -c "$(declare -f sh_ jobs_q); EDGE_VM=$EDGE_VM
  jobs_q 'unpack job runs slow -n 1' | grep -q 'stopped .*stopped by request'"
check "remove the jobs" quiet sh_ $EDGE_VM 'unpack job rm tick slow broken && unpack alert override service broken job_failed clear'
check "no job is left, nor any run's container" until_ok 6 sh -c "$(declare -f sh_); VMS='$VMS'
  limactl shell --workdir / $EDGE_VM unpack job ls 2>/dev/null | grep -q 'No jobs' || exit 1
  for vm in \$VMS; do test -z \"\$(limactl shell --workdir / \$vm sudo docker ps -aq --filter label=unpack.service.hook=job)\" || exit 1; done"
check "broken made again has none of the removed job's runs" sh_ $EDGE_VM 'unpack deploy -f /tmp/jobs.yaml -y broken >/dev/null 2>&1 &&
  unpack job runs broken | grep -q "No runs yet." && unpack job rm broken'

sh_ $EDGE_VM 'unpack service rm alerty; unpack alert override service alerty container_down clear
  unpack alert override service alerty service_degraded clear; unpack alert channel rm hook; unpack alert channel rm mail
  unpack alert channel rm discord; unpack alert channel rm teams; unpack alert channel rm telegram' \
  >>"$S/alert-setup.log" 2>&1

echo "== 6g (continued). Draining machines"
NODE2_VM=${NODE_VMS##* }
# lima-unpack-node2 drains: a replicated service moves off it, a global one stays, a service with its volume there can't move and is
# stopped, the job placed on it moves, and a job pinned to it is paused. Then it resumes.
sh_ $EDGE_VM 'cat >/tmp/drain.yaml <<"YAML"
services:
  dweb:
    image: busybox:1.37
    command: [sleep, "86400"]
    deploy: {replicas: 3}
  dglobal:
    image: busybox:1.37
    command: [sleep, "86400"]
    deploy: {mode: global}
  ddb:
    image: busybox:1.37
    command: [sleep, "86400"]
    volumes: [ddata:/data]
    x-machines: lima-unpack-node2
  djob-a: &job
    image: busybox:1.37
    command: [echo, hi]
    x-schedule: "@daily"
  djob-b: *job
  djob-c: *job
  dpin:
    image: busybox:1.37
    command: [echo, pinned]
    x-schedule: "* * * * *"
    x-machines: lima-unpack-node2
volumes:
  ddata:
YAML
cat >/tmp/drain-new.yaml <<"YAML"
services:
  dnew:
    image: busybox:1.37
    command: [sleep, "86400"]
    x-machines: lima-unpack-node2
YAML'
nocolor() { sed 's/\x1b\[[0-9;]*m//g'; }
# running SERVICE VM: how many of the service's containers run on the VM.
running() { sh_ "$2" "sudo docker ps -q --filter label=unpack.service.name=$1 | wc -l" 2>/dev/null | tr -d ' '; }
check "deploy the drain project" quiet sh_ $EDGE_VM 'unpack deploy -f /tmp/drain.yaml -y'
job_on_node2=$(sh_ $EDGE_VM 'unpack job ls' 2>/dev/null | nocolor | awk '$1 ~ /^djob-/ && $3 == "lima-unpack-node2" {print $1}')
check "a job and a dweb replica are on lima-unpack-node2 ($job_on_node2)" sh -c "test -n '$job_on_node2' &&
  test \"\$($(declare -f sh_ running); running dweb $NODE2_VM)\" -ge 1"
sh_ $EDGE_VM 'unpack machine drain lima-unpack-node2 -y' 2>&1 | nocolor >"$S/drain-pinned.txt"
check "without --stop-pinned, the drain lists what can't move and is cancelled" sh -c "
  grep -q \"can't move service ddb: its volume ddata is on this machine\" '$S/drain-pinned.txt' &&
  grep -q \"can't move job dpin: x-machines allows no other active machine\" '$S/drain-pinned.txt' &&
  grep -q 'lima-unpack-node2 is active again' '$S/drain-pinned.txt'"
check "and lima-unpack-node2 isn't draining" sh -c "$(declare -f sh_); EDGE_VM=$EDGE_VM; ! sh_ \$EDGE_VM 'unpack machine ls' |
  grep -q draining"
sh_ $EDGE_VM 'unpack machine drain lima-unpack-node2 --stop-pinned -y' 2>&1 | nocolor >"$S/drain.txt"
check "drain lima-unpack-node2 with --stop-pinned" grep -q 'lima-unpack-node2 is draining' "$S/drain.txt"
check "the plan moved dweb and $job_on_node2, and kept dglobal" sh -c "grep -q 'move service dweb' '$S/drain.txt' &&
  grep -q 'move job $job_on_node2 to' '$S/drain.txt' && grep -q 'keep global service dglobal' '$S/drain.txt'"
check "machine ls shows lima-unpack-node2 draining" sh -c "$(declare -f sh_); EDGE_VM=$EDGE_VM; sh_ \$EDGE_VM 'unpack machine ls' |
  grep lima-unpack-node2 | grep -q 'Up, draining'"
check "dweb has no container on lima-unpack-node2, and 3 elsewhere" sh -c "$(declare -f sh_ running)
  test \"\$(running dweb $NODE2_VM)\" = 0 && test \"\$((\$(running dweb $EDGE_VM) + \$(running dweb $NODE1_VM)))\" = 3"
check "dglobal still runs on lima-unpack-node2" test "$(running dglobal $NODE2_VM)" = 1
check "ddb is stopped on lima-unpack-node2" test "$(running ddb $NODE2_VM)" = 0
check "no job is left on lima-unpack-node2 but the paused dpin" sh -c "$(declare -f sh_ nocolor); EDGE_VM=$EDGE_VM
  sh_ \$EDGE_VM 'unpack job ls' | nocolor | grep -E '^ *d(job|pin)' | grep ' lima-unpack-node2 ' >'$S/drain-jobs.txt'
  test \"\$(wc -l <'$S/drain-jobs.txt' | tr -d ' ')\" = 1 && grep -q '^ *dpin .*paused' '$S/drain-jobs.txt'"
dpin_runs() { sh_ $EDGE_VM 'unpack job runs dpin -n 200' 2>/dev/null | grep -c ' succeeded '; }
dpin_before=$(dpin_runs)
sleep 65
check "the paused job didn't run" test "$(dpin_runs)" = "$dpin_before"
check "a deploy can't place a service on the draining machine" sh -c "$(declare -f sh_); EDGE_VM=$EDGE_VM
  sh_ \$EDGE_VM 'unpack deploy -f /tmp/drain-new.yaml -y' 2>&1 | grep -q 'lima-unpack-node2, is draining'"
sh_ $EDGE_VM 'unpack machine resume lima-unpack-node2' 2>&1 | nocolor >"$S/resume.txt"
check "resume starts ddb and unpauses dpin" sh -c "grep -q 'Started container .* of service ddb' '$S/resume.txt' &&
  grep -q 'Unpaused job dpin' '$S/resume.txt' && grep -q 'lima-unpack-node2 is active again' '$S/resume.txt'"
check "ddb runs on lima-unpack-node2 again" test "$(running ddb $NODE2_VM)" = 1
check "lima-unpack-node2 isn't draining" sh -c "$(declare -f sh_); EDGE_VM=$EDGE_VM; ! sh_ \$EDGE_VM 'unpack machine ls' |
  grep -q draining"
check "dpin runs again" until_ok 20 sh -c "$(declare -f sh_ dpin_runs); EDGE_VM=$EDGE_VM; test \"\$(dpin_runs)\" -gt $dpin_before"
sh_ $EDGE_VM 'unpack rm dweb dglobal ddb; unpack job rm djob-a djob-b djob-c dpin; unpack volume rm -f -y ddata -m lima-unpack-node2' \
  >"$S/drain-cleanup.log" 2>&1

echo "== 6h. Secrets"
# Every machine holds the same cluster key. A secret is sealed in the cluster store, and a global service gets it on
# each machine as a file and an environment variable. Then a new value, a redeploy, and credentials stored unsealed
# (as an older version did) being sealed after the daemons restart.
store() { sh_ "$1" "sudo python3 /tmp/unpack/test/corro_store.py $2"; }
key_id() { sh_ "$1" 'sudo python3 -c "import json; print(json.load(open(\"/var/lib/unpack/cluster.key\"))[\"id\"])"'; }
ids=""
for vm in $VMS; do ids="$ids $(key_id "$vm")"; done
check "every machine has the cluster key file, mode 600" sh -c "for vm in $VMS; do
  limactl shell --workdir / \$vm sudo stat -c %a /var/lib/unpack/cluster.key | grep -qx 600 || exit 1; done"
check "it's the same key everywhere ($ids)" test "$(echo $ids | tr ' ' '\n' | sort -u | wc -l | tr -d ' ')" = 1
for i in $(seq 30); do
  sh_ $EDGE_VM 'unpack secret ls' >"$S/secret-ls-0.txt" 2>&1
  grep -q "Waiting for" "$S/secret-ls-0.txt" || break
  sleep 2
done
check "secrets can be stored: no machine is waiting for the key" sh -c "! grep -q 'Waiting for' '$S/secret-ls-0.txt'"
check "store a secret" quiet sh_ $EDGE_VM 'printf %s e2e-db-value-1 | unpack secret set e2e/db'
store $EDGE_VM 'get secrets:value/e2e/db' >"$S/secret-raw.txt" 2>&1
check "it's sealed in the cluster store" sh -c "grep -q unpack-sealed:v1: '$S/secret-raw.txt' &&
  ! grep -q e2e-db-value '$S/secret-raw.txt'"
check "no machine's store files contain the value" sh -c "for vm in $VMS; do
  limactl shell --workdir / \$vm sudo grep -rqa e2e-db-value /var/lib/unpack/corrosion && exit 1; done; true"
sh_ $EDGE_VM "cat >/tmp/secrets-app.yaml <<'YAML'
services:
  vault:
    image: busybox:1.37
    command: [sleep, '86400']
    deploy:
      mode: global
    environment:
      DB_PASSWORD: secret://db
    secrets:
      - db
      - source: db
        target: /etc/app/db.txt
        uid: '1234'
        mode: 0440
    configs:
      - source: app-conf
        target: /etc/app/app.conf
configs:
  app-conf:
    content: e2e-config-value-1
secrets:
  db:
    external: true
    name: e2e/db
YAML"
check "deploy a global service that uses it" quiet sh_ $EDGE_VM 'unpack deploy -f /tmp/secrets-app.yaml -y'
# in_vault VM CMD runs CMD in the vault container on VM.
in_vault() { sh_ "$1" "sudo docker exec \$(sudo docker ps -qf name=vault) sh -c '$2'"; }
for vm in $VMS; do
  check "$vm: the file and the variable have the value" test "$(in_vault "$vm" 'cat /run/secrets/db; echo -n /; printenv DB_PASSWORD')" = \
    "e2e-db-value-1/e2e-db-value-1"
done
for vm in $VMS; do
  check "$vm: the config is in the container" test "$(in_vault "$vm" 'cat /etc/app/app.conf')" = e2e-config-value-1
done
# The cluster store records a config's name, not its contents: those stay in each machine's own database.
check "no machine's store files contain the config's contents" sh -c "for vm in $VMS; do
  limactl shell --workdir / \$vm sudo grep -rqa e2e-config-value /var/lib/unpack/corrosion && exit 1; done; true"
vault_ids() { for vm in $VMS; do sh_ "$vm" 'sudo docker ps -qf name=vault'; done | sort | tr '\n' ' '; }
before=$(vault_ids)
check "redeploying it unchanged" quiet sh_ $EDGE_VM 'unpack deploy -f /tmp/secrets-app.yaml -y'
check "keeps the same containers: the config compares equal" test "$(vault_ids)" = "$before"
check "the files' owners and modes" test "$(in_vault $EDGE_VM 'stat -c %u:%a /run/secrets/db /etc/app/db.txt | tr "\n" " "')" = \
  "0:400 1234:440 "
sh_ $EDGE_VM 'unpack secret ls' >"$S/secret-ls-1.txt" 2>&1
check "secret ls: used by vault, no value shown" sh -c "grep 'e2e/db' '$S/secret-ls-1.txt' | grep -q 'vault' &&
  ! grep -q 'needs redeploy\|e2e-db-value' '$S/secret-ls-1.txt'"
check "a new value" quiet sh_ $EDGE_VM 'printf %s e2e-db-value-2 | unpack secret set e2e/db'
sh_ $EDGE_VM 'unpack secret ls' >"$S/secret-ls-2.txt" 2>&1
check "secret ls: vault needs a redeploy" grep -q 'vault (needs redeploy)' "$S/secret-ls-2.txt"
check "the running containers keep the old value" test "$(in_vault $EDGE_VM 'cat /run/secrets/db')" = e2e-db-value-1
check "redeploy" quiet sh_ $EDGE_VM 'unpack deploy -f /tmp/secrets-app.yaml -y'
for vm in $VMS; do
  check "$vm: the new value" test "$(in_vault "$vm" 'cat /run/secrets/db; echo -n /; printenv DB_PASSWORD')" = \
    "e2e-db-value-2/e2e-db-value-2"
done
sh_ $EDGE_VM 'unpack secret ls' >"$S/secret-ls-3.txt" 2>&1
check "secret ls: up to date" sh -c "grep -q vault '$S/secret-ls-3.txt' && ! grep -q 'needs redeploy' '$S/secret-ls-3.txt'"
check "a secret in use isn't deleted" sh_ $EDGE_VM '! unpack secret rm e2e/db 2>/dev/null'
sh_ $EDGE_VM "sed 's|name: e2e/db|name: e2e/missing|' /tmp/secrets-app.yaml >/tmp/missing.yaml
  unpack deploy -f /tmp/missing.yaml -y; echo exit=\$?" >"$S/secret-missing.txt" 2>&1
check "a deploy that needs a missing secret fails, and says which" sh -c "! grep -q exit=0 '$S/secret-missing.txt' &&
  grep -q \"e2e/missing', which isn't stored in the cluster\" '$S/secret-missing.txt'"
# Credentials an older version stored as they are: a channel, written straight into the cluster store.
plain='{"name":"oldhook","webhook":{"url":"http://192.0.2.1/x","secret":"e2e-plain-secret"}}'
check "store an unsealed channel, as before" store $EDGE_VM "put alerts:channel/oldhook '$plain'"
check "it reads, unsealed" sh_ $EDGE_VM 'unpack alert channel ls | grep -q oldhook'
for vm in $VMS; do sh_ "$vm" 'sudo systemctl restart unpack'; done
for i in $(seq 60); do
  test "$(sh_ $EDGE_VM 'unpack machine ls 2>/dev/null' | grep -c ' Up ')" = 3 &&
    store $EDGE_VM 'get alerts:channel/oldhook' 2>/dev/null | grep -q unpack-sealed:v1: && break
  sleep 3
done
store $EDGE_VM 'get alerts:channel/oldhook' >"$S/oldhook-raw.txt" 2>&1
check "after the restart, the leader sealed it" sh -c "grep -q unpack-sealed:v1: '$S/oldhook-raw.txt' &&
  ! grep -q e2e-plain-secret '$S/oldhook-raw.txt'"
sh_ $EDGE_VM 'unpack alert channel ls' >"$S/channel-ls.txt" 2>&1
check "it still reads, without its secret" sh -c "grep -q oldhook '$S/channel-ls.txt' &&
  ! grep -q e2e-plain-secret '$S/channel-ls.txt'"
store $EDGE_VM 'get snapshots:target/s3' >"$S/target-raw.txt" 2>&1
check "the snapshot target's credentials are sealed too" sh -c "grep -q unpack-sealed:v1: '$S/target-raw.txt' &&
  ! grep -q e2e-secret-key '$S/target-raw.txt'"
check "the service still has its secret after the restarts" test "$(in_vault $EDGE_VM 'cat /run/secrets/db')" = e2e-db-value-2
# After the restarts, a machine's API may answer a little later than it shows as up: retry until the service is gone
# from every machine. The secret is unused only once the cluster store has caught up.
sh_ $EDGE_VM 'unpack alert channel rm oldhook
  for i in $(seq 30); do unpack service rm vault; unpack ls 2>/dev/null | grep -q "^vault " || break; sleep 2; done
  for i in $(seq 15); do unpack secret rm e2e/db && break; sleep 2; done' >>"$S/secret-setup.log" 2>&1
check "the service and the secret are removed" sh_ $EDGE_VM '! unpack ls 2>/dev/null | grep -q "^vault " &&
  ! unpack secret ls 2>/dev/null | grep -q "^e2e/db "'

echo "== 6i. Certificates and TLS"
# Caddy gets certificates from Pebble, a test ACME CA, on unpack-node1. Its challenge DNS server answers every name
# with unpack-edge's address, except bad.e2e.test: an address nothing answers on. Pebble's own HTTPS certificate is
# signed by a root made here, which the TLS settings trust. A second Pebble checks that a new CA is used for new
# certificates while the old ones stay.
NODE1=$(sh_ "$NODE1_VM" "ip -4 -br addr show eth0 | awk '{print \$3}' | cut -d/ -f1")
tlslog() { "$@" >>"$S/tls.log" 2>&1; }
tlslog sh_ "$NODE1_VM" "set -e; sudo rm -rf /tmp/pebble; mkdir /tmp/pebble; cd /tmp/pebble
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=e2e-root \
    -keyout root.key -out root.pem
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=pebble -keyout key.pem -out req.csr
  printf 'subjectAltName=IP:$NODE1\n' >ext.cnf
  openssl x509 -req -in req.csr -CA root.pem -CAkey root.key -CAcreateserial -days 2 -extfile ext.cnf -out cert.pem
  for p in 14000 14001; do
    printf '{\"pebble\":{\"listenAddress\":\"0.0.0.0:%s\",\"managementListenAddress\":\"0.0.0.0:%s\",\"certificate\":\"/certs/cert.pem\",\"privateKey\":\"/certs/key.pem\",\"httpPort\":80,\"tlsPort\":443,\"ocspResponderURL\":\"\",\"externalAccountBindingRequired\":false}}' \
      \$p \$((p + 1000)) >pebble-\$p.json
  done
  chmod 644 *
  sudo docker rm -f e2e-challtest e2e-pebble-14000 e2e-pebble-14001 >/dev/null 2>&1 || true
  sudo docker run -d --name e2e-challtest --network host ghcr.io/letsencrypt/pebble-challtestsrv:latest \
    -defaultIPv4 $EDGE -defaultIPv6 '' -http01 '' -https01 '' -tlsalpn01 '' -doh '' -dnsserver :8053 -management :8055
  for p in 14000 14001; do
    sudo docker run -d --name e2e-pebble-\$p --network host -e PEBBLE_VA_NOSLEEP=1 -e PEBBLE_WFE_NONCEREJECT=0 \
      -v /tmp/pebble:/certs:ro ghcr.io/letsencrypt/pebble:latest -config /certs/pebble-\$p.json -dnsserver 127.0.0.1:8053
  done
  sleep 3
  curl -fsS -d '{\"host\":\"bad.e2e.test\",\"addresses\":[\"192.0.2.1\"]}' http://127.0.0.1:8055/add-a"
limactl copy "$NODE1_VM:/tmp/pebble/root.pem" "$S/pebble-root.pem" && limactl copy "$S/pebble-root.pem" "$EDGE_VM:/tmp/pebble-root.pem"
check "Pebble answers with the root made for it" sh_ $EDGE_VM "curl -fsS --cacert /tmp/pebble-root.pem https://$NODE1:14000/dir >/dev/null"
check "Caddy deploys on every machine" tlslog sh_ $EDGE_VM 'echo y | unpack caddy deploy'
check "TLS settings are saved" tlslog sh_ $EDGE_VM "unpack caddy tls set --email e2e@example.com \
  --ca https://$NODE1:14000/dir --ca-root /tmp/pebble-root.pem"
sh_ $EDGE_VM 'unpack caddy tls show' >"$S/tls-show.txt" 2>&1
check "and shown" sh -c "grep -q 'e2e@example.com' '$S/tls-show.txt' && grep -q 'https://$NODE1:14000/dir' '$S/tls-show.txt' &&
  grep -q '1 certificate' '$S/tls-show.txt' && ! grep -q 'Not applied' '$S/tls-show.txt'"
caddyfiles_have() {
  for i in $(seq 30); do
    ok=1
    for vm in $VMS; do sh_ "$vm" "sudo grep -q '$1' /var/lib/unpack/caddy/Caddyfile" || ok=0; done
    [ $ok = 1 ] && return 0
    sleep 2
  done
  return 1
}
roots_written() {
  for vm in $VMS; do sh_ "$vm" 'sudo grep -q BEGIN /var/lib/unpack/caddy/acme-ca-root.pem' || return 1; done
}
check "every machine's Caddyfile has them" caddyfiles_have "acme_ca https://$NODE1:14000/dir"
check "and the root next to it" roots_written
sh_ $EDGE_VM "cat >/tmp/certs-app.yaml <<'YAML'
services:
  certs:
    image: traefik/whoami
    x-ports:
      - ok.e2e.test:80/https
      - bad.e2e.test:80/https
YAML
unpack deploy -f /tmp/certs-app.yaml -y" >>"$S/tls.log" 2>&1
# cert_status FILE: the status as JSON. cert_rows FILE HOST TEST prints how many rows for HOST pass TEST, a Python
# expression of r, the row.
cert_status() { sh_ $EDGE_VM 'unpack caddy cert status -o json 2>/dev/null' >"$1"; }
cert_rows() {
  python3 -c 'import json,sys; rows=json.load(open(sys.argv[1]))
print(sum(1 for r in rows if r.get("hostname") == sys.argv[2] and eval(sys.argv[3])))' "$@" 2>/dev/null || echo 0
}
wait_rows() { # FILE HOST TEST N: wait up to 3 minutes for N rows
  for i in $(seq 60); do
    cert_status "$1"
    [ "$(cert_rows "$1" "$2" "$3")" -ge "$4" ] && return 0
    sleep 3
  done
  return 1
}
pebble1='r.get("served") and r["served"]["issuer"].startswith("Pebble")'
wait_rows "$S/certs-1.json" ok.e2e.test "$pebble1" 3
check "ok.e2e.test: every machine serves Pebble's certificate" test "$(cert_rows "$S/certs-1.json" ok.e2e.test "$pebble1")" = 3
check "the same certificate everywhere" test "$(python3 -c 'import json,sys
print(len({r["served"]["sha256"] for r in json.load(open(sys.argv[1])) if r.get("hostname") == "ok.e2e.test" and r.get("served")}))' "$S/certs-1.json")" = 1
check "one machine obtained it, as its last attempt says" test "$(cert_rows "$S/certs-1.json" ok.e2e.test \
  'r.get("lastAttempt") and r["lastAttempt"]["succeeded"]')" -ge 1
check "HTTPS reaches the service" sh_ $EDGE_VM 'curl -fsSk -m 10 --resolve ok.e2e.test:443:127.0.0.1 https://ok.e2e.test/ | grep -q ^Hostname:'
failed='r.get("lastAttempt") and r["lastAttempt"].get("error") and not r.get("served")'
wait_rows "$S/certs-2.json" bad.e2e.test "$failed" 1
check "bad.e2e.test: not served, with the CA's error" test "$(cert_rows "$S/certs-2.json" bad.e2e.test "$failed")" -ge 1
sh_ $EDGE_VM 'unpack caddy cert status' >"$S/cert-status.txt" 2>&1
check "the table shows both" sh -c "grep -q 'ok.e2e.test' '$S/cert-status.txt' && grep -q 'bad.e2e.test.*failed' '$S/cert-status.txt'"
for vm in $VMS; do sh_ "$vm" 'sudo systemctl restart unpack'; done
wait_rows "$S/certs-3.json" bad.e2e.test "$failed" 1
check "the error is still there after unpackd restarts" test "$(cert_rows "$S/certs-3.json" bad.e2e.test "$failed")" -ge 1

# A new CA: new certificates come from it, the existing one stays.
old_issuer=$(python3 -c 'import json,sys
print(next(r["served"]["issuer"] for r in json.load(open(sys.argv[1])) if r.get("hostname") == "ok.e2e.test" and r.get("served")))' "$S/certs-1.json")
check "switch to the second Pebble" tlslog sh_ $EDGE_VM "unpack caddy tls set --ca https://$NODE1:14001/dir --ca-root /tmp/pebble-root.pem"
check "every machine's Caddyfile follows" caddyfiles_have "acme_ca https://$NODE1:14001/dir"
sh_ $EDGE_VM "sed -i 's/bad.e2e.test/new.e2e.test/' /tmp/certs-app.yaml && unpack deploy -f /tmp/certs-app.yaml -y" >>"$S/tls.log" 2>&1
new_ca="r.get(\"served\") and r[\"served\"][\"issuer\"] != \"$old_issuer\""
wait_rows "$S/certs-4.json" new.e2e.test "$new_ca" 3
check "new.e2e.test comes from the second Pebble on every machine" test "$(cert_rows "$S/certs-4.json" new.e2e.test "$new_ca")" = 3
check "ok.e2e.test keeps its certificate" test "$(cert_rows "$S/certs-4.json" ok.e2e.test "r.get(\"served\") and r[\"served\"][\"issuer\"] == \"$old_issuer\"")" = 3

echo "== 6i-b. Webhooks"
# Every machine's Caddy serves the webhook hostname and passes deliveries to its own machine, which checks them against
# the hook's secret and keeps them in the cluster store for a client to collect.
NODE2_VM=${NODE_VMS##* }
check "the webhook hostname is set" tlslog sh_ $EDGE_VM 'unpack hook host hooks.e2e.test'
check "every machine's Caddyfile serves it" caddyfiles_have 'https://hooks.e2e.test'
hook_secret=$(sh_ $EDGE_VM 'unpack hook add shop 2>/dev/null' | sed -n 's/^Secret: *//p')
check "a hook gets a secret" test -n "$hook_secret"
payload='{"ref":"refs/heads/main","after":"0123456789abcdef0123456789abcdef01234567"}'
sig=$(printf %s "$payload" | openssl dgst -sha256 -hmac "$hook_secret" | sed 's/^.*= //')
# post VM HEADER...: sends the payload to the hook through VM's Caddy, and prints the HTTP status.
post() {
  local vm=$1
  shift
  local hdrs="" h
  for h in "$@"; do hdrs="$hdrs -H '$h'"; done
  sh_ "$vm" "curl -sk -m 10 -o /dev/null -w '%{http_code}' --resolve hooks.e2e.test:443:127.0.0.1 $hdrs \
    --data-binary '$payload' https://hooks.e2e.test/shop"
}
# Caddy needs the certificate first: wait for a signed delivery to go through.
for i in $(seq 60); do
  [ "$(post $EDGE_VM "X-Hub-Signature-256: sha256=$sig" 'X-GitHub-Event: push')" = 202 ] && break
  sleep 3
done
check "a signed GitHub delivery through edge is kept" test "$(sh_ $EDGE_VM 'unpack hook ls shop' | grep -c ' push ')" = 1
check "and through node-1" test "$(post $NODE1_VM "X-Hub-Signature-256: sha256=$sig" 'X-GitHub-Event: push')" = 202
check "a GitLab delivery with the token" test "$(post $NODE2_VM "X-Gitlab-Token: $hook_secret" 'X-Gitlab-Event: Push Hook')" = 202
check "an unsigned delivery is refused" test "$(post $EDGE_VM 'X-GitHub-Event: push')" = 401
# The signature with its last digit changed: to 1 when it's 0, as 0 would leave it right.
[ "${sig: -1}" = 0 ] && badsig=${sig%?}1 || badsig=${sig%?}0
check "so is a wrong signature" test "$(post $EDGE_VM "X-Hub-Signature-256: sha256=$badsig" 'X-GitHub-Event: push')" = 401
check "and a wrong token" test "$(post $EDGE_VM 'X-Gitlab-Token: nope')" = 401
check "a hook without a secret doesn't exist" test "$(sh_ $EDGE_VM "curl -sk -m 10 -o /dev/null -w '%{http_code}' \
  --resolve hooks.e2e.test:443:127.0.0.1 --data-binary x https://hooks.e2e.test/other")" = 404
# Only edge has the CLI set up; the three came in through different machines.
sh_ $EDGE_VM 'unpack hook ls shop' >"$S/hook-ls.txt" 2>&1
check "the three kept through different machines are listed, with their sources" sh -c "test \$(grep -c 'shop' '$S/hook-ls.txt') = 3 &&
  grep -q 'gitlab *Push Hook' '$S/hook-ls.txt'"
ids=$(awk 'NR > 1 && $2 == "shop" {print $1}' "$S/hook-ls.txt" | tr '\n' ' ')
check "deleting them empties the list" sh_ $EDGE_VM "unpack hook rm $ids && unpack hook ls | grep -q 'No deliveries waiting'"
check "without the hostname, the Caddyfiles drop the site" sh -c "VMS='$VMS'
  limactl shell --workdir / $EDGE_VM unpack hook host --unset >/dev/null && sleep 5 &&
  for vm in \$VMS; do ! limactl shell --workdir / \$vm sudo grep -q 'https://hooks.e2e.test' /var/lib/unpack/caddy/Caddyfile || exit 1; done"
tlslog sh_ $EDGE_VM 'unpack secret rm hook/shop'

echo "== 6j. DNS challenge, wildcards and uploaded certificates"
# Caddy is built from the unpack-apps recipe with the RFC 2136 provider. BIND on unpack-node1 serves the zone
# dns.e2e.test and takes updates signed with a TSIG key, kept as a cluster secret. A third Pebble checks DNS-01
# challenges against BIND, so the wildcard *.apps.dns.e2e.test gets a real DNS-01 certificate.
TSIG=$(openssl rand -base64 32)
tlslog sh_ "$NODE1_VM" "set -e; sudo rm -rf /tmp/bind; mkdir -p /tmp/bind/zones; cd /tmp/bind
  cat >named.conf <<'CONF'
key \"acme\" { algorithm hmac-sha256; secret \"$TSIG\"; };
options { directory \"/var/cache/bind\"; listen-on port 53 { $NODE1; }; listen-on-v6 { none; };
  recursion no; allow-query { any; }; dnssec-validation no; };
zone \"dns.e2e.test\" { type master; file \"/var/lib/bind/dns.e2e.test.zone\"; allow-update { key \"acme\"; }; };
CONF
  printf '\$TTL 30\n@ IN SOA ns.dns.e2e.test. admin.dns.e2e.test. 1 30 30 600 30\n@ IN NS ns.dns.e2e.test.\nns IN A $NODE1\n' \
    >zones/dns.e2e.test.zone
  chmod -R a+rwX /tmp/bind
  sudo docker rm -f e2e-bind e2e-pebble-14002 >/dev/null 2>&1 || true
  sudo docker run -d --name e2e-bind --network host -v /tmp/bind/named.conf:/etc/bind/named.conf:ro \
    -v /tmp/bind/zones:/var/lib/bind --entrypoint /usr/sbin/named ubuntu/bind9:latest -g -c /etc/bind/named.conf -u bind
  sed 's/14000/14002/; s/15000/15002/' /tmp/pebble/pebble-14000.json >/tmp/pebble/pebble-14002.json
  chmod 644 /tmp/pebble/pebble-14002.json
  sudo docker run -d --name e2e-pebble-14002 --network host -e PEBBLE_VA_NOSLEEP=1 -e PEBBLE_WFE_NONCEREJECT=0 \
    -v /tmp/pebble:/certs:ro ghcr.io/letsencrypt/pebble:latest -config /certs/pebble-14002.json -dnsserver $NODE1:53
  sleep 3"
check "BIND serves the zone" sh_ $EDGE_VM "dig +short @$NODE1 ns.dns.e2e.test A | grep -qx $NODE1"

dnsset="unpack caddy tls dns set rfc2136 --secret key=e2e/tsig --option server=$NODE1:53 --option key_name=acme \
  --option key_alg=hmac-sha256 --resolver $NODE1:53"
sh_ $EDGE_VM "printf %s '$TSIG' | unpack secret set e2e/tsig" >>"$S/tls.log" 2>&1
# Caddy runs the default image here, which has Cloudflare only.
sh_ $EDGE_VM "$dnsset" >"$S/dns-refused.txt" 2>&1
check "the default Caddy has no RFC 2136 provider, so the setting is refused" grep -q 'has no rfc2136 DNS provider' "$S/dns-refused.txt"
check "tls show lists the default image's providers" sh_ $EDGE_VM "unpack caddy tls show | grep -q \"Caddy's DNS providers: cloudflare\$\""

# Building Caddy takes a few minutes.
check "Caddy builds from the recipe with RFC 2136" tlslog sh_ $EDGE_VM 'cd /tmp/unpack/apps/caddy &&
  sudo docker build -q --build-arg DNS_PROVIDERS=rfc2136 -t caddy-e2e:1 . && sg docker -c "unpack image push caddy-e2e:1"'
check "and deploys on every machine" tlslog sh_ $EDGE_VM 'echo y | unpack caddy deploy --image caddy-e2e:1'
providers_known() {
  for i in $(seq 30); do
    sh_ $EDGE_VM "unpack caddy tls show" 2>/dev/null | grep -q "Caddy's DNS providers: rfc2136" && return 0
    sleep 2
  done
  return 1
}
check "tls show lists rfc2136" providers_known
check "the DNS setting is saved now" tlslog sh_ $EDGE_VM "$dnsset"
check "with the third Pebble as the CA" tlslog sh_ $EDGE_VM "unpack caddy tls set --ca https://$NODE1:14002/dir --ca-root /tmp/pebble-root.pem"
check "every machine's Caddyfile follows" caddyfiles_have "acme_ca https://$NODE1:14002/dir"
creds_private() {
  for vm in $VMS; do
    sh_ "$vm" "test \"\$(sudo stat -c %a /var/lib/unpack/caddy/dns/key)\" = 600 &&
      test \"\$(sudo stat -c %a /var/lib/unpack/caddy/dns)\" = 700 && sudo grep -qx '$TSIG' /var/lib/unpack/caddy/dns/key &&
      ! sudo grep -qF '$TSIG' /var/lib/unpack/caddy/Caddyfile" || return 1
  done
}
check "the TSIG key is in a root-only file on every machine, not in the Caddyfile" creds_private

sh_ $EDGE_VM "cat >/tmp/wild-app.yaml <<'YAML'
services:
  wild:
    image: traefik/whoami
    x-ports:
      - '*.apps.dns.e2e.test:80/https'
YAML
unpack deploy -f /tmp/wild-app.yaml -y" >>"$S/tls.log" 2>&1
check "the wildcard site uses the DNS challenge" caddyfiles_have 'dns rfc2136'
wild='r.get("served") and "*.apps.dns.e2e.test" in r["served"]["names"] and r["served"]["issuer"].startswith("Pebble")'
wait_rows "$S/certs-5.json" '*.apps.dns.e2e.test' "$wild" 3
check "*.apps.dns.e2e.test: every machine serves a wildcard certificate from Pebble" \
  test "$(cert_rows "$S/certs-5.json" '*.apps.dns.e2e.test' "$wild")" = 3
sh_ "$NODE1_VM" 'sudo docker logs e2e-bind 2>&1' >"$S/bind.log"
check "Caddy created the challenge record in BIND, signed with the key" \
  grep -q "signer \"acme\" approved" "$S/bind.log"
check "a hostname under the wildcard reaches the service" sh_ $EDGE_VM \
  'curl -fsSk -m 10 --resolve shop.apps.dns.e2e.test:443:127.0.0.1 https://shop.apps.dns.e2e.test/ | grep -q ^Hostname:'

# Uploaded certificates. Dates are set with Python, to make one that expires in 2 days after 88 days of life.
sh_ $EDGE_VM 'python3 -c "import cryptography" 2>/dev/null || pip install -q --break-system-packages cryptography' >>"$S/tls.log" 2>&1
sh_ $EDGE_VM "cat >/tmp/mkcert.py <<'PY'
import datetime, sys
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
out, days_left, days_old = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
key = ec.generate_private_key(ec.SECP256R1())
name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'up.e2e.test')])
now = datetime.datetime.now(datetime.timezone.utc)
cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key())
  .serial_number(x509.random_serial_number()).not_valid_before(now - datetime.timedelta(days=days_old))
  .not_valid_after(now + datetime.timedelta(days=days_left))
  .add_extension(x509.SubjectAlternativeName([x509.DNSName('up.e2e.test')]), critical=False)
  .sign(key, hashes.SHA256()))
open(out + '.crt', 'wb').write(cert.public_bytes(serialization.Encoding.PEM))
open(out + '.key', 'wb').write(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
  serialization.NoEncryption()))
PY
python3 /tmp/mkcert.py /tmp/up-short 2 88 && python3 /tmp/mkcert.py /tmp/up-long 60 30" >>"$S/tls.log" 2>&1
fingerprint() { sh_ $EDGE_VM "openssl x509 -in $1 -noout -fingerprint -sha256 | cut -d= -f2 | tr -d : | tr A-F a-f"; }
short_fp=$(fingerprint /tmp/up-short.crt)
long_fp=$(fingerprint /tmp/up-long.crt)
check "a certificate with the wrong key is refused" sh_ $EDGE_VM '! unpack caddy cert add up --cert /tmp/up-short.crt --key /tmp/up-long.key 2>/dev/null'
check "a certificate is uploaded" tlslog sh_ $EDGE_VM 'unpack caddy cert add up --cert /tmp/up-short.crt --key /tmp/up-short.key'
check "and listed" sh_ $EDGE_VM 'unpack caddy cert uploaded | grep -q "^up .*up.e2e.test"'
store $EDGE_VM 'get caddy-certs:up' >"$S/cert-raw.txt" 2>&1
check "its key is sealed in the store" sh -c "grep -q unpack-sealed:v1: '$S/cert-raw.txt' &&
  ! grep -q 'PRIVATE KEY' '$S/cert-raw.txt'"
sh_ $EDGE_VM "sed -i 's/new.e2e.test/up.e2e.test/' /tmp/certs-app.yaml && unpack deploy -f /tmp/certs-app.yaml -y" >>"$S/tls.log" 2>&1
up="r.get(\"uploaded\") == \"up\" and r.get(\"served\") and r[\"served\"][\"sha256\"] == \"$short_fp\""
wait_rows "$S/certs-6.json" up.e2e.test "$up" 3
check "up.e2e.test: every machine serves the uploaded certificate" test "$(cert_rows "$S/certs-6.json" up.e2e.test "$up")" = 3
alert_has() { # TEXT [ABSENT]: wait up to 90 seconds for a firing alert's line to contain TEXT, or with ABSENT, for none
  for i in $(seq 45); do
    if sh_ $EDGE_VM 'unpack alert ls --firing' 2>/dev/null | grep -q "Certificate for.*$1"; then
      [ -z "${2:-}" ] && return 0
    else
      [ -n "${2:-}" ] && return 0
    fi
    sleep 2
  done
  return 1
}
check "it expires in 2 days: a critical certificate_expiry alert fires" alert_has 'uploaded as up'
sh_ $EDGE_VM 'unpack alert ls --firing' >"$S/cert-alert.txt" 2>&1
check "critical" sh -c "grep 'uploaded as up' '$S/cert-alert.txt' | grep -qi critical"
check "a replacement is uploaded under the same name" tlslog sh_ $EDGE_VM 'unpack caddy cert add up --cert /tmp/up-long.crt --key /tmp/up-long.key'
up2="r.get(\"uploaded\") == \"up\" and r.get(\"served\") and r[\"served\"][\"sha256\"] == \"$long_fp\""
wait_rows "$S/certs-7.json" up.e2e.test "$up2" 3
check "every machine serves the replacement" test "$(cert_rows "$S/certs-7.json" up.e2e.test "$up2")" = 3
check "and the alert resolves" alert_has 'uploaded as up' absent
check "the uploaded certificate is removed" tlslog sh_ $EDGE_VM 'unpack caddy cert rm up'
gone='not r.get("uploaded")'
wait_rows "$S/certs-8.json" up.e2e.test "$gone" 3
check "and no machine serves it any more" test "$(cert_rows "$S/certs-8.json" up.e2e.test "$gone")" = 3
gone_everywhere() { # PATH: wait up to a minute for PATH to be gone from every machine
  for i in $(seq 30); do
    ok=1
    for vm in $VMS; do sh_ "$vm" "sudo test ! -e $1" || ok=0; done
    [ $ok = 1 ] && return 0
    sleep 2
  done
  return 1
}
check "the certificate files are gone from every machine" gone_everywhere /var/lib/unpack/caddy/certs
not_served="r.get(\"served\") is None or r[\"served\"][\"sha256\"] != \"$long_fp\""
wait_rows "$S/certs-9.json" up.e2e.test "$not_served" 3
check "and no machine's Caddy serves it" test "$(cert_rows "$S/certs-9.json" up.e2e.test "$not_served")" = 3

# Caddy removed before the wildcard site and the DNS setting: each machine keeps a Caddyfile naming RFC 2136, which
# the default image lacks. That Caddy fails to start with it, and the machines then give it a fresh one (#42).
sh_ $EDGE_VM 'unpack rm caddy; unpack rm wild; unpack caddy tls dns clear; unpack secret rm e2e/tsig' >>"$S/tls.log" 2>&1
check "each machine kept its Caddyfile with RFC 2136" caddyfiles_have 'dns rfc2136'
check "the default image deploys anyway" tlslog sh_ $EDGE_VM 'echo y | unpack caddy deploy --image ""'
check "and its Caddyfiles have no RFC 2136" sh -c "$(declare -f sh_)
  for vm in $VMS; do limactl shell --workdir / \$vm sudo grep -q 'dns rfc2136' /var/lib/unpack/caddy/Caddyfile && exit 1; done; exit 0"
sh_ "$NODE1_VM" 'sudo docker rm -f e2e-bind e2e-pebble-14002' >/dev/null 2>&1
check "the DNS setting is cleared, and the credential files removed" gone_everywhere /var/lib/unpack/caddy/dns

echo "== 6i (continued). The caddy service's own config"
# The caddy service's own config wins over the settings.
sh_ $EDGE_VM "printf '{\n\tstorage uncloud\n\temail own@example.com\n}\n' >/tmp/own.Caddyfile &&
  echo y | unpack caddy deploy --caddyfile /tmp/own.Caddyfile" >>"$S/tls.log" 2>&1
sh_ $EDGE_VM 'unpack caddy tls show' >"$S/tls-show-2.txt" 2>&1
check "with its own email in the caddy service's config, show says the settings aren't applied" \
  grep -q 'Not applied.*email' "$S/tls-show-2.txt"
check "and the Caddyfiles have its email, not the settings" sh -c "$(declare -f sh_ caddyfiles_have)
  VMS='$VMS'; caddyfiles_have 'email own@example.com' &&
  ! limactl shell --workdir / $EDGE_VM sudo grep -q 'acme_ca https://$NODE1' /var/lib/unpack/caddy/Caddyfile"

sh_ $EDGE_VM 'unpack rm certs; unpack caddy tls set --clear; unpack rm caddy' >>"$S/tls.log" 2>&1
sh_ "$NODE1_VM" 'sudo docker rm -f e2e-challtest e2e-pebble-14000 e2e-pebble-14001' >/dev/null 2>&1
check "Caddy and the test app are removed, and the settings cleared" sh_ $EDGE_VM '! unpack ls 2>/dev/null | grep -qE "^(caddy|certs) " &&
  unpack caddy tls show 2>/dev/null | grep -q "Email: *none"'

echo "== 7. Security"
check "registry: machine to remote machine allowed" sh_ $EDGE_VM 'curl -fsS -m 5 -o /dev/null http://10.210.1.1:51500/v2/'
check "registry: local container blocked" \
  sh_ $EDGE_VM '! sudo docker run --rm --network unpack busybox:1.37 nc -w 3 10.210.0.1 51500 </dev/null'
check "registry: container to remote machine blocked" \
  sh_ $EDGE_VM '! sudo docker run --rm --network unpack busybox:1.37 nc -w 3 10.210.1.1 51500 </dev/null'
probe=${NODE_VMS##* }
for n in 1 2; do
  key=$(sed 's/.*#[^.]*\.//' "$S/join-$n")
  code=$(sh_ "$probe" "pub=\$(head -c32 /dev/urandom | xxd -p -c64); curl -sk -m 10 -o /dev/null -w '%{http_code}' \
    https://$EDGE:8443/v1/join -d '{\"key\":\"$key\",\"hostname\":\"rogue\",\"publicKey\":\"'\$pub'\",\"endpoints\":[\"192.0.2.9:51820\"]}'")
  check "spent key $n refused (got HTTP $code)" test "$code" = 403
done
code=$(sh_ "$probe" "curl -sk -m 10 -o /dev/null -w '%{http_code}' https://$EDGE:8443/v1/join -d '{\"key\":\"bogus\"}'")
check "bogus key refused (got HTTP $code)" test "$code" = 401

echo "== 8. Join service stops cleanly"
secs=$(sh_ $EDGE_VM 'start=$(date +%s); sudo systemctl stop unpack-join-server; echo $(( $(date +%s) - start ))')
result=$(sh_ $EDGE_VM 'systemctl show -p Result --value unpack-join-server')
check "systemctl stop took ${secs}s (result: $result)" test "$secs" -lt 10 -a "$result" = success

echo "== 9. Upgrading unpackd"
retry() { local n=$1; shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 3; done; return 1; }
# A release server on the edge VM: 99.0.0 is this build, 98.0.0 has an unpackd that reports its version but never
# starts, 97.0.0's archive doesn't match its checksum, and 100.0.0-rc.1 is a pre-release.
for r in "99.0.0" "98.0.0 broken" "97.0.0 tampered" "100.0.0-rc.1 prerelease"; do
  EDGE_VM=$EDGE_VM "$REPO/test/lima-release.sh" $r >>"$S/upgrade.log" 2>&1 || fail "publish release $r"
done

# node-1 runs hardened like the unit scripts/install.sh writes, so the upgrade goes through its sandbox.
sh_ "$NODE1_VM" "sudo systemctl stop unpack; sudo systemctl reset-failed unpack 2>/dev/null
  sudo systemd-run --unit unpack -p Type=notify -p Restart=always -p NoNewPrivileges=true -p ProtectSystem=full \
    -p ProtectControlGroups=true -p ProtectHome=read-only -p ProtectKernelTunables=true -p PrivateTmp=true \
    -p 'RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK' -p RestrictNamespaces=true \
    /usr/local/bin/unpackd --release-url $RELEASES >/dev/null"
check "node-1 is back, hardened" retry 30 sh_ $EDGE_VM 'unpack machine ls 2>/dev/null | grep -E "^node-1 " | grep -q " Up "'
check "unpackd under ProtectSystem can't write its own binary" \
  sh_ "$NODE1_VM" '! sudo nsenter -t $(systemctl show -p MainPID --value unpack) -m sh -c "touch /usr/local/bin/unpackd" 2>/dev/null'

# A service on lima-unpack-node2 whose container must keep running through the upgrades.
sh_ $EDGE_VM 'cat >/tmp/upgrade.yaml <<"YAML"
services:
  up-web:
    image: nginx:alpine
    x-machines: [lima-unpack-node2]
YAML
unpack deploy -f /tmp/upgrade.yaml -y' >"$S/upgrade.log" 2>&1
upstarted() { sh_ unpack-node2 'sudo docker inspect -f "{{.Id}} {{.State.StartedAt}}" $(sudo docker ps -qf name=up-web)'; }
up_before=$(upstarted)
check "a service runs on lima-unpack-node2 ($up_before)" test -n "$up_before"

sh_ $EDGE_VM 'unpack machine upgrade --check 2>&1' | tee -a "$S/upgrade.log" >"$S/upgrade-check.txt"
check "--check lists the 3 machines' newer releases, without the pre-release" \
  test "$(grep -c '0.0.0-e2e .*99.0.0, 98.0.0, 97.0.0' "$S/upgrade-check.txt")" = 3

out=$(sh_ $EDGE_VM 'unpack machine upgrade lima-unpack-node2 --version 97.0.0 -y 2>&1'); echo "$out" >>"$S/upgrade.log"
check "a release that doesn't match its checksum is refused" grep -q "doesn't match the release's checksum" <<<"$out"

out=$(sh_ $EDGE_VM 'unpack machine upgrade lima-unpack-node2 --version 98.0.0 -y 2>&1'); echo "$out" >>"$S/upgrade.log"
check "an unpackd that doesn't start is rolled back" grep -q "the new unpackd didn't come up.*0.0.0-e2e is running again" <<<"$out"
check "lima-unpack-node2 runs the old unpackd again" \
  sh_ unpack-node2 'test "$(/usr/local/bin/unpackd version -o "{{.Version}}")" = 0.0.0-e2e && systemctl is-active -q unpack'
check "lima-unpack-node2 is Up on 0.0.0-e2e" \
  retry 20 sh_ $EDGE_VM 'unpack machine ls 2>/dev/null | grep -E "^lima-unpack-node2 " | grep " Up " | grep -q "0.0.0-e2e"'

out=$(sh_ $EDGE_VM 'unpack machine upgrade --all -y 2>&1'); echo "$out" >>"$S/upgrade.log"
check "upgrade all: the newest release, 99.0.0, on 3 machines" test "$(grep -c 'runs unpackd 99.0.0' <<<"$out")" = 3
check "upgrade all: one at a time, the connected machine last" \
  test "$(grep '^Upgrading' <<<"$out" | sed 's/\x1b\[[0-9;]*m//g' | tail -1 | awk '{print $2}')" = smoke-1
sh_ $EDGE_VM 'unpack machine ls 2>/dev/null' >"$S/upgrade-machines.txt"
check "all 3 machines are Up on 99.0.0" test "$(grep ' Up ' "$S/upgrade-machines.txt" | grep -c '99.0.0')" = 3
check "the binaries are 99.0.0, the old one kept" sh_ "$NODE1_VM" \
  'test "$(/usr/local/bin/unpackd version -o "{{.Version}}")" = 99.0.0 && sudo test -x /var/lib/unpack/upgrade/unpackd.old'
check "the service's container kept running" test "$(upstarted)" = "$up_before"

out=$(sh_ $EDGE_VM 'unpack machine upgrade node-1 --version 98.0.0 -y 2>&1')
check "no downgrades" grep -q "upgrades only go to newer versions, not back to 98.0.0" <<<"$out"
out=$(sh_ $EDGE_VM 'unpack machine upgrade node-1 -y 2>&1')
check "already the newest release" grep -q "is already the newest release" <<<"$out"
check "the cluster still deploys across the upgraded machines" \
  sh_ $EDGE_VM 'unpack run -n up-check --replicas 3 traefik/whoami >>/tmp/upgrade-run.log 2>&1'
sh_ $EDGE_VM 'unpack rm up-check; unpack rm up-web' >>"$S/upgrade.log" 2>&1

echo "== 10. Install codes and boot files"
# Flatcar installs: a code stands for a join key and the new machine's Ignition config, sealed in the cluster store.
# Every machine's Caddy serves the boot files under /boot/ on the hook hostname. The real install runs in
# test/e2e-flatcar.sh; this checks the API, the files and the refusals across the cluster.
sh_ $EDGE_VM 'sudo systemctl start unpack-join-server && unpack hook host --unset >/dev/null' >>"$S/boot.log" 2>&1
out=$(sh_ $EDGE_VM 'unpack machine code create --join-url https://'$EDGE':8443 2>&1')
echo "$out" >>"$S/boot.log"
check "a code needs the hook hostname" grep -q "has no hook hostname" <<<"$out"
check "a hook can't be called boot" sh_ $EDGE_VM '! unpack hook add boot >/dev/null 2>&1'
# Caddy serves the hook hostname with an uploaded, self-signed certificate.
sh_ $EDGE_VM 'unpack hook host boot.e2e.test && echo y | unpack caddy deploy &&
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=boot.e2e.test \
    -addext subjectAltName=DNS:boot.e2e.test -keyout /tmp/boot.key -out /tmp/boot.crt 2>/dev/null &&
  unpack caddy cert add boot --cert /tmp/boot.crt --key /tmp/boot.key' >>"$S/boot.log" 2>&1
sh_ $EDGE_VM 'echo "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEe2eTestKeyOnlyForTheE2eTestsXXXXXXXXXXXXXX e2e" >/tmp/e2e.pub'
out=$(sh_ $EDGE_VM 'unpack machine code create --name fc-1 --join-url https://'$EDGE':8443 --disk /dev/vda --wipe \
  --ssh-key /tmp/e2e.pub --cluster e2e 2>&1')
echo "$out" >>"$S/boot.log"
code=$(sed -n 's/^Install code: //p' <<<"$out")
check "a code is made ($code), with the iPXE line" test "$(grep -Ec '^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$' <<<"$code") \
$(grep -c "chain https://boot.e2e.test/boot/ipxe?code=$code" <<<"$out")" = "1 1"
check "its join key is on edge's join service, named fc-1" sh_ $EDGE_VM 'sudo unpackd join key list 2>/dev/null | grep -q fc-1'
# boot VM PATH [CURL ARGS]: GET through VM's own Caddy, printing the body; the status goes to $S/boot-status.
boot() {
  local vm=$1 path=$2
  shift 2
  sh_ "$vm" "curl -sk -m 20 -o /tmp/boot-body -D /tmp/boot-headers -w '%{http_code}' --resolve boot.e2e.test:443:127.0.0.1 \
    $* 'https://boot.e2e.test$path' >/tmp/boot-status; cat /tmp/boot-body" 2>/dev/null
  sh_ "$vm" 'cat /tmp/boot-status' >"$S/boot-status" 2>/dev/null
}
status_is() { test "$(cat "$S/boot-status")" = "$1"; }
for _ in $(seq 60); do # Caddy needs the certificate first
  boot $EDGE_VM /boot/installer.ign >/dev/null; status_is 200 && break; sleep 3
done
boot $EDGE_VM /boot/installer.ign >"$S/installer.ign"
check "installer.ign through edge: Ignition 3.3.0 with the installer" sh -c "python3 -c 'import json,sys
c = json.load(open(sys.argv[1])); assert c[\"ignition\"][\"version\"] == \"3.3.0\"
assert c[\"systemd\"][\"units\"][0][\"name\"] == \"unpack-installer.service\"' '$S/installer.ign'"
boot "$NODE1_VM" "/boot/ipxe?code=$code" >"$S/boot.ipxe"
check "the iPXE script through node-1 boots Flatcar with the code" sh -c "status_() { test \"\$(cat '$S/boot-status')\" = 200; }
  status_ && head -1 '$S/boot.ipxe' | grep -qx '#!ipxe' && grep -q 'flatcar_production_pxe.vmlinuz .*unpack.boot=https://boot.e2e.test unpack.code=$code' '$S/boot.ipxe'"
boot "$NODE2_VM" "/boot/config?arch=$ARCH&code=$(tr 'A-Z' 'a-z' <<<"$code" | tr -d -)" >"$S/node.ign"
check "the machine's config through lima-unpack-node2, the code typed loosely" status_is 200
sh_ "$NODE2_VM" 'cat /tmp/boot-headers' >"$S/node.headers"
check "its headers: cluster, name, disk and wipe" sh -c "grep -qi '^X-Unpack-Cluster: e2e' '$S/node.headers' &&
  grep -qi '^X-Unpack-Name: fc-1' '$S/node.headers' && grep -qi '^X-Unpack-Disk: /dev/vda' '$S/node.headers' &&
  grep -qi '^X-Unpack-Wipe: true' '$S/node.headers'"
raw_sum=$(sh_ $EDGE_VM "curl -fsS $RELEASES/download/v99.0.0/unpack-99.0.0-$ARCH.raw | sha256sum | cut -d' ' -f1")
check "the config installs the cluster's unpackd 99.0.0 sysext, with its checksum" python3 -c "import json, sys, base64
c = json.load(open('$S/node.ign'))
f = {x['path']: x for x in c['storage']['files']}
raw = f['/opt/extensions/unpack/unpack-99.0.0-$ARCH.raw']['contents']
assert raw['source'] == '$RELEASES/download/v99.0.0/unpack-99.0.0-$ARCH.raw', raw
assert raw['verification']['hash'] == 'sha256-$raw_sum', raw
join = base64.b64decode(f['/etc/unpack/join']['contents']['source'].split(',', 1)[1]).decode()
assert join.startswith('https://$EDGE:8443#'), join
assert c['passwd']['users'][0]['sshAuthorizedKeys'][0].startswith('ssh-ed25519 AAAAC3')"
sh_ $EDGE_VM 'unpack machine code ls' >"$S/code-ls.txt" 2>&1
check "code ls: installing, fetched" sh -c "grep fc-1 '$S/code-ls.txt' | grep -q 'installing'"
sh_ "$NODE1_VM" "curl -sk -m 10 -o /dev/null --resolve boot.e2e.test:443:127.0.0.1 -d state=failed \
  --data-urlencode 'message=/dev/vda is not empty' 'https://boot.e2e.test/boot/report?code=$code'"
check "an installer's report shows in code ls" sh -c "unpack_ls() { limactl shell --workdir / $EDGE_VM unpack machine code ls; }
  unpack_ls 2>/dev/null | grep fc-1 | grep -q 'failed: /dev/vda is not empty'"

for i in $(seq 10); do boot "$NODE2_VM" "/boot/config?arch=$ARCH&code=AAAA-AAA$i" >/dev/null; done
boot "$NODE2_VM" "/boot/config?arch=$ARCH&code=$code" >/dev/null
check "10 wrong codes: lima-unpack-node2 refuses even the right one" status_is 429
boot $EDGE_VM "/boot/config?arch=$ARCH&code=$code" >/dev/null
check "edge still serves it" status_is 200

short=$(sh_ $EDGE_VM 'unpack machine code create --ttl 1m --join-url https://'$EDGE':8443 2>&1' | sed -n 's/^Install code: //p')
sleep 65
boot $EDGE_VM "/boot/config?arch=$ARCH&code=$short" >/dev/null
check "an expired code is gone (410)" status_is 410
check "code ls: expired" sh_ $EDGE_VM 'unpack machine code ls 2>/dev/null | grep -q expired'

id=$(awk '/fc-1/ {print $1}' "$S/code-ls.txt")
check "code rm deletes the code" sh_ $EDGE_VM "unpack machine code rm $id >/dev/null"
boot $EDGE_VM "/boot/config?arch=$ARCH&code=$code" >/dev/null
check "a deleted code is unknown" status_is 404
check "and its join key is revoked" sh_ $EDGE_VM '! sudo unpackd join key list 2>/dev/null | grep -q fc-1'
sh_ $EDGE_VM 'for id in $(unpack machine code ls 2>/dev/null | awk "NR>1 {print \$1}"); do unpack machine code rm $id; done
  unpack hook host --unset; unpack rm caddy; unpack caddy cert rm boot; sudo systemctl stop unpack-join-server' \
  >>"$S/boot.log" 2>&1

[ "${KEEP_VMS:-}" = 1 ] || for vm in $VMS; do limactl delete -f "$vm" >/dev/null 2>&1; done
echo
if [ $fails = 0 ]; then echo "ALL PASSED"; else echo "$fails FAILED, logs in $S"; fi
exit $fails
