#!/usr/bin/env bash
# Run the real daemon on this machine, create a one-machine cluster and deploy an app.
# For throwaway machines with Docker, sudo and sshd only: test/smoke.sh DIR_WITH_BINARIES
set -euo pipefail
sudo install "$1/unpack" "$1/unpackd" /usr/local/bin/
sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin --user-group unpack
sudo gpasswd --add "$USER" unpack
trap 'code=$?; [ $code = 0 ] || sudo journalctl -u unpack --no-pager -n 150; exit $code' EXIT

mkdir -p ~/.ssh && chmod 700 ~/.ssh && chmod go-w ~
ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/smoke
cat ~/.ssh/smoke.pub >> ~/.ssh/authorized_keys
chmod 600 ~/.ssh/authorized_keys
sudo systemctl start ssh
ssh-keyscan -H 127.0.0.1 >> ~/.ssh/known_hosts 2>/dev/null

# RELEASE_URL points upgrades at another release server, as in the Lima e2e.
sudo systemd-run --unit unpack -p Type=notify -p Restart=always /usr/local/bin/unpackd ${RELEASE_URL:+--release-url "$RELEASE_URL"}
unpack machine init "$USER@127.0.0.1" -i ~/.ssh/smoke -n smoke-1 --no-install --no-caddy --public-ip none --yes
unpack machine ls
unpack run -n web nginx:alpine
echo "== DNS and app"
for i in $(seq 15); do
  docker run --rm --network unpack --dns 10.210.0.1 busybox:1.37 wget -qO- -T 3 http://web.internal | grep -q "Welcome to nginx" && break
  [ "$i" -lt 15 ] || { echo "app is not reachable by name"; exit 1; }
  sleep 1
done
echo "== Registry: open to the machine, closed to containers"
curl -fsS -m 5 http://10.210.0.1:51500/v2/ >/dev/null
for net in unpack bridge; do
  if docker run --rm --network "$net" busybox:1.37 nc -w 3 10.210.0.1 51500 </dev/null; then
    echo "container on $net reached the registry"; exit 1
  fi
done
echo "SMOKE OK"
