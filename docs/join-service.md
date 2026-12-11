# Join service

The join service lets new machines join the cluster by themselves, with a one-line join string, instead of
being added over SSH with `unpack machine add`. It runs on one existing machine as `unpackd join serve`, and new
machines run `unpackd join agent`.

## Set it up

On a cluster machine that new nodes can reach (usually the public VPS), with `unpackd` installed by
`unpack machine init` or `unpack machine add`:

```sh
sudo cp scripts/unpack-join-server.service /etc/systemd/system/
sudo systemctl enable --now unpack-join-server
```

The unit runs `unpackd join serve --listen :8443` as the `unpack` user and keeps its data in
`/var/lib/unpack-join`. Open TCP 8443 to the networks your nodes join from.

On first start the service creates a self-signed TLS certificate (`tls.pem`, valid for 20 years). Nodes don't
check it against a certificate authority: the join string contains a hash of its public key, and the agent
refuses a service with any other key. Keep `tls.pem` when you move or rebuild the service, or old join
strings stop working.

## Keys

```sh
sudo unpackd join key create --url https://203.0.113.10:8443 --name node-1
sudo unpackd join key create --url https://203.0.113.10:8443 --uses 5 --ttl 1h
sudo unpackd join key list
sudo unpackd join key revoke ID
```

| Option | Default | Meaning |
|---|---|---|
| `--url` | (required) | Address nodes use to reach the service |
| `--name` | the node's hostname | Machine name. Only with `--uses 1` |
| `--uses` | 1 | How many different nodes may use the key |
| `--ttl` | 24h | How long new nodes may use it |

`key create` prints the join string once: `https://HOST:PORT#PIN.SECRET`. Only a SHA-256 hash of the secret
is stored, so a lost join string can't be recovered; create a new key.

**Use one key per node with a short TTL.** Join strings usually end up in cloud user-data or Ignition configs,
which any process on the machine, including containers, may be able to read from the cloud metadata service.
A multi-use key stays valuable until it expires or runs out, and a machine that joins is fully trusted. See
[Security](security.md#join-keys).

Revoking a key stops future joins with it. It doesn't remove machines that already joined: use
`unpack machine rm` for that.

### From the cluster API

`unpackd` serves the same keys over the cluster's gRPC API, in the `Join` service (`api/pb/join.proto`), so
tools such as the web console can manage them without SSH access to the join service's machine. It reads the
default data directory, `/var/lib/unpack-join`, and works once the service has started there (it has a
`tls.pem`).

| Call | Does |
|---|---|
| `ListJoinKeys` | Whether this machine runs the join service, and its keys. Send it to all machines (`machines: *`) to find the one that does |
| `CreateJoinKey` | `key create`: the same options, and the join string in the answer. `FailedPrecondition` if the service isn't set up on the machine |
| `RevokeJoinKey` | `key revoke` |

Send `CreateJoinKey` and `RevokeJoinKey` to the machine that runs the service (`machine: NAME`). Go clients call
`ListJoinKeys`, `CreateJoinKey` and `RevokeJoinKey` on `pkg/client`'s `Client`. Like `key list`, `ListJoinKeys`
never returns secrets or join strings: only their hashes are stored.

## Run the agent

```sh
echo 'https://203.0.113.10:8443#PIN.SECRET' | sudo install -D -m 600 /dev/stdin /etc/unpack/join
sudo unpackd join agent
```

On Flatcar, [`node.bu`](flatcar.md) does this with `unpack-join.service`. Options:

| Option | Default | Meaning |
|---|---|---|
| `--join-file` | `/etc/unpack/join` | File with the join string. Deleted after a successful join |
| `--public-ip` | `none` | `none`, `auto` or an IP: whether the node takes ingress traffic |
| `--wg-port` | 51820 | WireGuard port this node listens on |
| `--retry` | 15s | Wait between attempts |
| `--ready-timeout` | 5m | How long to wait for the first sync after joining |

The agent:

1. Does nothing if the machine is already a cluster member.
2. Asks the local `unpackd` for the node's WireGuard public key and endpoints.
3. Sends them with the key to the join service, retrying until it answers. It stops if the key needs replacing.
4. Hands the answer to the local `unpackd`, which joins the cluster.
5. Deletes the join file and waits for the first sync.

## Answers you may see

| Agent log | Cause | Fix |
|---|---|---|
| `unknown join key` (401) | Wrong or revoked key | Create a new key |
| `join key has expired` (403) | TTL passed before the node first joined | Create a new key |
| `join key is already used` (403) | Another node used up the key | Create a new key; use one key per node |
| `node was removed from the cluster, use a new join key` (403) | This node joined before and was removed | Create a new key |
| `... already exists` (409) | The `--name` is taken | Pick another name or remove the old machine |
| `join service certificate doesn't match the join string` | The service's `tls.pem` changed, or something else answers on that address | Check the URL; create a new key if `tls.pem` was replaced |
| `cluster is not available, see the join service log` (502) | The service can't reach its local `unpackd` | `journalctl -u unpack-join-server` and `-u unpack` on the service machine |
| `node joined but can't sync` | The node can't reach another machine's WireGuard port | Open UDP 51820 on at least one machine the node can reach |

The agent retries every `--retry` while the service can't be reached or answers 409, 502 or 503. When the
answer needs a new key (401 or 403), it stops with that answer and exits 1, so `systemctl status unpack-join`
shows it failed. Put a new join string in the join file and `systemctl restart unpack-join`.

A node that registered but lost the answer (for example, it rebooted mid-join) can ask again with the same
key, even after the key expired, and gets the same answer.

## How it works

- Joins are handled one at a time, because `unpackd` picks the next free subnet without a lock. Up to 64
  requests can wait; more get `busy, try again` (503).
- Keys live in `keys.json`, protected by an exclusive file lock shared by the service and the `key` commands.
  Files are written atomically with mode 0600. When the commands run as root, the files are given to the
  owner of the data directory, so the service can still read them.
- The service stops cleanly on SIGTERM and lets a join in progress finish, for up to 75 seconds.
