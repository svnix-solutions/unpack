# Unpack

Turns Linux machines into one container cluster. No Kubernetes, no control plane. Machines join by
themselves, also behind NAT, and run your Docker Compose apps.

> Early development. Not ready for production.

- **`unpackd`** runs on every machine: WireGuard mesh, cluster store, DNS, HTTPS ingress, image registry and
  the join service.
- **`unpack`** is the CLI you deploy with. It reaches the cluster over SSH.

## Quick start

Needs a published release, which `machine init` installs on the VPS: see [releasing](docs/development.md#releasing).
On a VPS with a public IP (open TCP 80, 443, 8443 and UDP 51820):

```sh
unpack machine init root@203.0.113.10 -n edge-1
```

Deploy a `compose.yaml`:

```yaml
services:
  web:
    image: traefik/whoami
    deploy:
      replicas: 3
    x-ports:
      - whoami.example.com:80/https
```

```sh
unpack deploy
```

Add machines over SSH with `unpack machine add`, or let them join on first boot with the
[join service](docs/join-service.md), for example [Flatcar nodes](docs/flatcar.md).

## Documentation

| | |
|---|---|
| [Getting started](docs/getting-started.md) | Install, create a cluster, deploy an app |
| [Architecture](docs/architecture.md) | How the parts fit together |
| [Deploying apps](docs/deploying-apps.md) | Compose on Unpack: ingress, placement, images, volumes, secrets |
| [Join service](docs/join-service.md) | Machines that join by themselves |
| [Flatcar nodes](docs/flatcar.md) | Flatcar Linux nodes from one Butane file |
| [Security](docs/security.md) | Trust model and hardening |
| [Operations](docs/operations.md) | Logs, upgrades, troubleshooting |
| [Development](docs/development.md) | Building, testing on local VMs, CI and releases |

## Different from Uncloud

- Machines join by themselves on first boot, also behind NAT
- Flatcar nodes install from one config file
- Containers can't reach the image registry
- No hosted services: Hub and `uncld.dev` domains are removed

## Credits

Unpack is built on [Uncloud](https://github.com/psviderski/uncloud) by Pasha Sviderski and
contributors. Most of the core is their work. Thank you. See [NOTICE](NOTICE).

Licensed under [Apache 2.0](LICENSE).
