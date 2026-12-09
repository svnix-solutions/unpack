# Architecture

## Overview

```
 laptop / CI                         cluster
┌──────────┐   SSH    ┌──────────────────────────────┐   WireGuard   ┌──────────────────────────────┐
│ unpack   │────────▶│ machine A                    │◀────────────▶│ machine B (may be behind NAT)│
│ (CLI)    │          │  unpackd ── Corrosion        │               │  unpackd ── Corrosion        │
└──────────┘          │  Docker   ── Caddy (ingress) │               │  Docker   ── Caddy (optional)│
                      │  join service (:8443)        │               │  join agent (first boot)     │
                      └──────────────────────────────┘               └──────────────────────────────┘
```

Every machine is equal. There is no leader and no control plane: each `unpackd` keeps a full copy of the
cluster state and can answer any request. The CLI connects to one machine over SSH, and that machine forwards
requests to the others over the mesh when needed.

## Components on each machine

| Component | What it does |
|---|---|
| `unpackd` | The machine daemon. Serves the gRPC API, manages WireGuard, Docker containers, DNS, the registry and Caddy's config. Runs as the `unpack` systemd service. |
| WireGuard interface `unpack` | Encrypted mesh between all machines (UDP 51820 by default). Peers use persistent keepalive, so machines behind NAT stay reachable. |
| Corrosion | Distributed SQLite store that replicates cluster state (machines, containers, config) by gossip. Runs as the `unpack-corrosion` Docker container on the host network. |
| Docker | Runs the service containers on the `unpack` bridge network. |
| Embedded DNS | Answers `<service>.internal` names for containers, on the machine IP, port 53. |
| Image registry (unregistry) | Serves images from the local Docker image store, so `unpack image push` sends only missing layers. |
| Caddy | Optional ingress on TCP 80/443 with automatic HTTPS. Certificates are shared through the cluster store. |

## Addresses

- The cluster network is `10.210.0.0/16` by default (`unpack machine init --network`).
- Each machine gets a `/24`: the first machine `10.210.0.0/24`, the next `10.210.1.0/24`, and so on.
- The machine itself uses the first address of its subnet (`10.210.N.1`). Containers get the rest.
- Machine-to-machine management traffic (API, gossip) uses IPv6 addresses in `fdcc::/16` on the WireGuard
  interface.

## Cluster state

Corrosion replicates state to every machine. Writes on one machine reach the others in about a second. Any
machine can serve reads, and a machine that was offline catches up when it reconnects. A new machine must
reach the cluster's store version before it takes part; the join flow passes that version along.

## How a machine joins

There are two ways:

1. **From the CLI over SSH:** `unpack machine add user@host`. The CLI installs Docker and `unpackd` on the
   machine and registers it.
2. **By itself on first boot:** the machine runs `unpackd join agent` with a join string. Use this for Flatcar
   nodes, machines behind NAT and anything provisioned by cloud-init or Ignition.

The second path, in order:

```
node                                   join service (on an existing machine)       local unpackd
 │ read /etc/unpack/join                         │                                        │
 │ ask local unpackd for its WireGuard key ──────┼───────────────────────────────────────▶│
 │ POST /v1/join  (TLS, certificate pinned) ────▶│ check key (hash, uses, expiry)         │
 │                                               │ Cluster/AddMachine ───────────────────▶│
 │                                               │ snapshot store version + peers         │
 │ ◀───────────────────────── JoinClusterRequest │                                        │
 │ Machine/JoinCluster on local unpackd          │                                        │
 │ delete join file, wait for first sync         │                                        │
```

The service handles one join at a time, because `unpackd` picks the next free subnet without a lock. A node
that registered but lost the answer can ask again with the same key and gets the same answer. See
[Join service](join-service.md).

## Deploying

`unpack deploy` reads a Compose file, builds or resolves images, plans container placement across machines
(respecting `x-machines`, volumes and resources) and applies the plan with rolling updates. Each container
is registered in the cluster store, which updates DNS records and Caddy's config on every machine.

## Source layout

| Path | Contents |
|---|---|
| `cmd/unpack` | CLI commands |
| `cmd/unpackd` | Daemon entry point, `join` and `dial-stdio` commands |
| `internal/join` | Join service, join agent and key store |
| `internal/machine` | Daemon: API servers, network, firewall, DNS, Docker, Caddy config, Corrosion |
| `internal/corrosion` | Corrosion API client |
| `pkg/client` | Client library used by the CLI: deploy, scheduler, Compose support |
| `pkg/api` | Shared API types |
| `api/pb` | gRPC protobuf definitions |
| `flatcar` | Butane config for nodes and the sysext build script |
| `scripts` | Install, uninstall and join-service unit files |
| `test` | Smoke test, join e2e test and the Lima end-to-end test |
