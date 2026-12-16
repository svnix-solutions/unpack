# Security

This page describes what Unpack protects, what it trusts, and what you should do before running anything
real on it.

## Trust model

- **Every machine in the cluster is fully trusted.** Machines talk over WireGuard, and the machine API
  (port 51000 on the WireGuard IPv6 network) has no authentication beyond the mesh. A machine that has joined
  can control the whole cluster.
- **Access to `unpackd`'s socket is admin access.** `/run/unpack/api/uncloud.sock` is owned by `root` and
  the `unpack` group (mode 0660). Anyone in that group, and the join service, can deploy privileged
  containers. Only add trusted users to the group.
- **The CLI connects over SSH**, so access to the cluster is controlled by who has SSH access to a machine
  with the socket.

## Network exposure

| Port | Exposed to | Purpose |
|---|---|---|
| UDP 51820 | Internet (at least one machine) | WireGuard mesh |
| TCP 80, 443 | Internet, on ingress machines | Caddy |
| TCP 8443 | Networks nodes join from | Join service |
| TCP 51000 | WireGuard only (`fdcc::/16`) | Machine API |
| UDP 51001 | WireGuard only | Corrosion gossip |
| TCP 51002 | localhost only | Corrosion API (bearer token) |
| TCP 51500 | Machines only, see below | Image registry |
| UDP/TCP 53 | Machine IP `10.210.N.1` | Internal DNS |
| TCP 51080 | Machine IP `10.210.N.1` | Webhook receiver, for Caddy; see [Webhooks](webhooks.md) |

`unpackd` adds an `UNPACK-INPUT` chain to iptables for the WireGuard, API, gossip and registry rules. It
doesn't install a default-deny firewall: anything else listening on the host stays reachable as before.

## Secrets and stored credentials

Secrets, and the credentials of snapshot targets, alert channels and Caddy's private keys, are sealed with the
cluster key before they go into the cluster store (see [Secrets](secrets.md)). The key is a file on each machine
(`/var/lib/unpack/cluster.key`, mode 0600) and never enters the cluster store, so the store's data, gossip and
backups of it don't reveal them.

- Any machine of the cluster can ask another for the key over the machine API, as it can already control the
  cluster. Root on a machine, or anyone with access to the API socket, can read the key and every secret.
- A container gets only the secrets its service declares. Environment variables are visible with `docker inspect`
  on its machine; files are written into the container's filesystem on that machine's disk.
- `configs:` contents, like environment variables, aren't in the cluster store: only on the machines that run the
  service, in their database and containers, unsealed.

## Image registry

The embedded registry has no authentication, so it must not be reachable from containers: a container could
otherwise read or overwrite any image on the machine. Unpack enforces this with iptables:

- It listens only on the machine IP (`10.210.N.1:51500`).
- Connections over WireGuard from another machine's address (`10.210.M.1`) are accepted.
- Every other connection to it is dropped, except over the loopback interface (the machine itself).

This is checked by `test/smoke.sh` and `test/e2e-lima.sh`. **Containers with `network_mode: host`, or
privileged containers, run in the host's network and can still reach the registry.** Don't run untrusted
code that way.

## Builds from git

The `Build` service runs a repository's Dockerfile with the machine's Docker, so whoever can call the cluster
API can run build steps on any machine, as they can already run containers there. The steps run in BuildKit's
build containers, not on the host.

- Only `https://` and `ssh://` repositories are cloned, never local paths on the machine.
- The build context and Dockerfile must stay inside the checkout; symlinks that point out of it are refused, so a
  repository can't make the machine send its own files to the build.
- Credentials (a token or an SSH key) are held in memory for the build and never written to disk. Use read-only
  deploy keys.
- `FetchFiles` follows the same rules, and returns only files from the repository: a symlink that points out of it is
  refused, as are paths with `..` or a leading `/`.
- For ssh, give the trusted host keys. Without them the server's key is trusted on first use and returned, so
  the caller can pin it; a key that doesn't match a pinned one fails the build.

## Join keys

- Join secrets are 256-bit random values. Only their SHA-256 hashes are stored.
- The agent trusts the join service by the hash of its public key, carried in the join string, not by a
  certificate authority. The connection uses TLS 1.3 only.
- A key allows a limited number of nodes until it expires, and is checked on every join.

The main risk is **where the join string is stored**. In cloud user-data or Ignition configs it can often be
read from the instance metadata service (`169.254.169.254`) by any process on the node, including containers,
and it stays there after the node has joined. With a multi-use key, a compromised container could register a
rogue machine, which would then be fully trusted.

Do this:

1. Create **one key per node** (`--uses 1`, the default) with a **short TTL** (`--ttl 1h`).
2. Block the metadata service for containers, for example on each machine:
   `iptables -I DOCKER-USER -d 169.254.169.254 -j DROP`.
3. Revoke keys you no longer need: `unpackd join key revoke ID`.
4. Limit TCP 8443 to the networks nodes join from.

The cluster API's `Join` service manages the same keys (see [Join service](join-service.md#from-the-cluster-api)),
so anyone with access to the cluster API can create keys. That adds no new access: the cluster API can already run
any container on any machine.

The join service runs with access to the `unpackd` socket, so a compromise of it is a compromise of the
cluster. It is a small Go HTTPS handler with request size limits and timeouts, but treat it as a sensitive
service and only expose it when you're adding nodes.

## Updates

- `scripts/install.sh` downloads `unpackd` over HTTPS from GitHub releases but doesn't verify it against
  `checksums.txt` yet. Flatcar nodes do check the hash of the sysext image.
- Flatcar nodes never reboot for OS updates on their own (`REBOOT_STRATEGY=off`). Plan regular rolling
  reboots, or nodes keep running without security fixes.

## Reporting a vulnerability

Report security issues privately to SVNIX Solutions, not in a public GitHub issue.
