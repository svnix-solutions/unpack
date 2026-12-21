# Unpack documentation

Unpack turns a set of Linux machines into one container cluster. There is no Kubernetes and no control plane:
every machine runs the same daemon, and you deploy with Docker Compose files.

> Early development. Not ready for production.

| Guide | Read it to |
|---|---|
| [Architecture](architecture.md) | understand the parts and how they talk to each other |
| [Getting started](getting-started.md) | install the CLI, create a cluster and deploy a first app |
| [Flatcar nodes](flatcar.md) | provision Flatcar Linux machines that join on first boot, or install bare machines by netboot or from a USB stick with an install code |
| [Join service](join-service.md) | run the join service and manage join keys |
| [Deploying apps](deploying-apps.md) | write Compose files for Unpack: ingress, placement, images, volumes |
| [Security](security.md) | know what is protected, what isn't, and how to harden a cluster |
| [Metrics](metrics.md) | know what resource usage each machine collects and keeps, and how to read it |
| [Certificates and TLS](tls.md) | see the certificates Caddy serves and their errors, and choose the ACME CA and email |
| [Secrets](secrets.md) | store secrets in the cluster and give them to services as files or environment variables |
| [Webhooks](webhooks.md) | receive a git host's push events, or other webhooks, for a client the internet can't reach |
| [Volume snapshots](snapshots.md) | snapshot volumes to S3 or a file, encrypted, and restore them |
| [Alerts](alerts.md) | get notified by webhook, Slack, email, Discord, Teams or Telegram when machines, containers or snapshots go wrong |
| [Operations](operations.md) | ports, files, logs, upgrades and troubleshooting |
| [Development](development.md) | build, test locally on VMs, CI and releases |

## Two binaries

- **`unpack`** is the CLI. It runs on your laptop or in CI and reaches the cluster over SSH.
- **`unpackd`** is the daemon. It runs on every machine and also contains the join service and the join
  agent (`unpackd join ...`).

## Relationship to Uncloud

Unpack is built on [Uncloud](https://github.com/psviderski/uncloud) by Pasha Sviderski and contributors, at
commit `e8f2e37`. Most of the core (mesh networking, cluster store, scheduler, ingress) is their work. Unpack
changes:

- Machines can join by themselves on first boot, including from behind NAT ([join service](join-service.md)).
- Flatcar Linux is a first-class target, packaged as a systemd-sysext image ([Flatcar nodes](flatcar.md)).
- Containers cannot reach the embedded image registry ([security](security.md#image-registry)).
- No hosted services: the Uncloud Hub and the managed `uncld.dev` DNS are removed.

The daemon still speaks the Uncloud API (version 0.22.0), so some names keep the Uncloud spelling, such as the
API socket `/run/unpack/api/uncloud.sock` and the `uncloud-client-version` gRPC header.
