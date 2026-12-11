# Operations

## Files and services on a machine

| Path | Contents |
|---|---|
| `/usr/local/bin/unpackd` | Daemon, installed by `scripts/install.sh` (`/usr/bin/unpackd` on Flatcar) |
| `/etc/systemd/system/unpack.service`, `unpack.socket` | Daemon units |
| `/var/lib/unpack` | Machine state, WireGuard keys and the Corrosion database (`corrosion/`) |
| `/var/lib/unpack/metrics.db` | Resource usage history of the machine and its containers ([metrics](metrics.md)). Safe to delete while `unpackd` is stopped |
| `/run/unpack/api/uncloud.sock` | API socket for the CLI (group `unpack`) |
| `/var/lib/unpack-join` | Join service data: `keys.json`, `tls.pem`, `lock` |
| `/etc/unpack/join` | Join string on a new node, deleted after joining |

| systemd unit / container | Role |
|---|---|
| `unpack.service` | `unpackd` |
| `unpack-corrosion` (Docker container) | Corrosion cluster store |
| `caddy` service (Docker containers) | Ingress, if deployed |
| `unpack-join-server.service` | Join service, on the machine you set it up on |
| `unpack-join.service` | Join agent, on Flatcar nodes until they join |

## Logs

From your laptop, across all machines:

```sh
unpack machine logs                    # unpackd
unpack machine logs corrosion docker   # other system services
unpack machine logs -m edge-1          # one machine
unpack logs SERVICE                    # an app's containers
unpack caddy logs
```

On a machine: `journalctl -u unpack`, `journalctl -u unpack-join-server`, `docker logs unpack-corrosion`.

## Cluster health

```sh
unpack machine ls      # state of every machine, endpoints, versions
unpack machine rtt     # round-trip times between machines
unpack wg show         # WireGuard peers and handshakes on a machine
```

A machine shown as `Down` or `Suspect` can't be reached by the others. Check that it's running and that at
least one side of each pair can reach the other's WireGuard port.

## Upgrades

- **unpackd** on regular Linux machines: run `scripts/install.sh` again on the machine with
  `UNPACK_VERSION=X.Y.Z`, or `unpack machine add --version` for new machines. Upgrade one machine at a time.
  On Flatcar, see [Flatcar nodes](flatcar.md#updates).
- **Caddy**: `unpack caddy deploy` upgrades it on all machines with a rolling update.
- **The CLI**: install the new release. Every request carries the client's version and the minimum daemon
  version it needs, and the daemon rejects incompatible requests (it accepts clients from API version 0.20.0
  on). If you see a version error, upgrade whichever side is older.

## Removing a machine

```sh
unpack machine rm NAME
```

This removes the machine from the cluster and resets it. To also uninstall the software, run
`scripts/uninstall.sh` on the machine.

## Troubleshooting

### `unpackd` fails to start: `corrosion service did not become ready`

The daemon waits up to 60 seconds for Corrosion to answer. When it doesn't, the daemon logs the container's
state and its last 30 log lines before exiting, as `Corrosion is not ready.` and `Corrosion log:` lines:

```sh
journalctl -u unpack | grep -E "Corrosion is not ready|Corrosion log"
```

- `status=restarting` with a non-zero `exit_code`: Corrosion is crashing. The log lines show why, often a port
  already in use (51001, 51002) or a damaged database in `/var/lib/unpack/corrosion`.
- `oom_killed=true`: the machine is out of memory.
- `status=running` with no errors: Corrosion is slow to start, for example on an overloaded machine. systemd
  restarts the daemon, which usually succeeds the second time.

### A new node doesn't join

See the table in [Join service](join-service.md#answers-you-may-see). On the node:
`journalctl -u unpack-join -u unpack`.

### Containers can't resolve `*.internal` names

Containers must be on the `unpack` network (all services deployed by Unpack are). Check the DNS server with
`dig @10.210.N.1 SERVICE.internal` on the machine, and `unpack machine logs` for `dns-resolver` messages.

### `systemctl stop unpack-join-server` is slow

The service waits for a join in progress to finish, for up to 75 seconds. With no join running it stops at
once.
