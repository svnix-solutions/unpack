# Getting started

This guide creates a cluster with one public VPS, adds more machines and deploys an app.

## What you need

- A Linux VPS with a public IP, reachable as root (or a sudo user) over SSH with a key. The installer uses
  Docker's [get.docker.com](https://get.docker.com) script, so any distribution it supports works; Ubuntu LTS
  is the one tested.
- Open on the VPS: **TCP 80, 443** (ingress), **TCP 8443** (join service, only if machines join by themselves)
  and **UDP 51820** (WireGuard).
- Your SSH key in `ssh-agent` or at `~/.ssh/id_ed25519`.

## 1. Install the CLI

From a release, pick the archive for your system (`unpack_macos_arm64.tar.gz`, `unpack_linux_amd64.tar.gz`, ...)
on the [releases page](https://github.com/svnix-solutions/unpack/releases):

```sh
curl -fsSLO https://github.com/svnix-solutions/unpack/releases/download/vX.Y.Z/unpack_macos_arm64.tar.gz
tar -xzf unpack_macos_arm64.tar.gz
sudo install unpack /usr/local/bin/
unpack version
```

Until the first release is published, build it from source (Go 1.26 or newer):

```sh
git clone https://github.com/svnix-solutions/unpack.git && cd unpack
go build -o unpack ./cmd/unpack
sudo install unpack /usr/local/bin/
```

## 2. Create the cluster

```sh
unpack machine init root@203.0.113.10 -n edge-1
```

This connects over SSH, installs Docker and `unpackd` (the latest release, or the one given with `--version`),
creates the cluster and deploys Caddy. It also creates a context named `default` in
`~/.config/unpack/config.yaml`, so later commands know where the cluster is.

Useful flags:

| Flag | Use |
|---|---|
| `-n NAME` | Machine name (default: its hostname) |
| `-c CONTEXT` | Context name, if you manage several clusters |
| `--public-ip auto\|none\|IP` | Whether this machine takes ingress traffic |
| `--no-caddy` | Skip Caddy; deploy it later with `unpack caddy deploy` |
| `--no-install` | Docker and `unpackd` are already installed |
| `--network CIDR` | Cluster network (default `10.210.0.0/16`) |

Check it:

```sh
unpack machine ls
```

## 3. Add machines

Choose one way per machine.

**Over SSH**, when you can reach the machine:

```sh
unpack machine add root@198.51.100.7 -n worker-1
```

Add `--public-ip none` for machines that shouldn't take ingress traffic.

**By itself on first boot**, for Flatcar nodes, machines behind NAT or automated provisioning: set up the
[join service](join-service.md) on the VPS, create a join string, and put it on the new machine. For Flatcar,
follow [Flatcar nodes](flatcar.md).

## 4. Deploy an app

Create `compose.yaml`:

```yaml
services:
  web:
    image: traefik/whoami
    deploy:
      replicas: 3
    x-ports:
      - whoami.example.com:80/https
```

Point `whoami.example.com` (a DNS A record) at the public IP of the machine(s) running Caddy, then:

```sh
unpack deploy
```

The CLI shows the plan and asks for confirmation (`-y` skips it). Caddy gets a certificate for the hostname and
balances requests across the three replicas, wherever they run.

Quick checks:

```sh
unpack ls                  # services
unpack ps                  # containers and the machines they run on
unpack logs web            # logs from all replicas
```

To get hostnames without listing each one, set a cluster domain with a wildcard DNS record and leave the
hostname out of `x-ports`: see [Deploying apps](deploying-apps.md#ingress).

## Next

- [Deploying apps](deploying-apps.md) for everything Compose can do on Unpack
- [Security](security.md) before you put anything real on the cluster
- [Operations](operations.md) for logs, upgrades and troubleshooting
