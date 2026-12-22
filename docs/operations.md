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

## Draining a machine

Before maintenance, such as an OS update or a reboot, drain the machine:

```sh
unpack machine drain NAME                  # shows the plan and asks
unpack machine drain NAME --stop-pinned -y # also stops what can't move, without asking
unpack machine resume NAME                 # afterwards
```

The machine is marked as draining first, so deploys place no new containers, jobs or volumes on it. A deploy whose
service can only run there (its `x-machines`, or a volume on it) fails until the machine resumes. Then the plan shows
what happens to what's there:

- **Replicated services** move: new containers start on other machines, then the ones on the drained machine are
  removed. Pre-deploy hooks don't run, and containers on other machines aren't changed.
- **Global services**, such as Caddy, keep running there. Deploys still update them.
- **Scheduled jobs** move to the active machine with the fewest jobs.
- **Services and jobs that can't move**, because their volume is on the machine or their `x-machines` allows no
  other active machine, are listed with the reason. `--stop-pinned` stops those services' containers on the machine
  and pauses those jobs: they have no scheduled runs, though `unpack job run` still works. Without it the drain is
  cancelled, and the machine is active again.
- **Capacity:** the plan warns when another machine would go over 90% of its memory, counting each moved container
  at what it uses now.

`unpack machine ls` shows the machine as `Up, draining`, and `unpack job ls` shows paused jobs. Draining a machine
that's already draining plans again and keeps what was stopped. The machine must be up.

`unpack machine resume` starts the containers the drain stopped and unpauses the jobs it paused (runs missed while
paused aren't caught up), then makes the machine active. Nothing else moves back: the next deploy spreads containers
again. Volumes don't move: to move one, snapshot it and restore it on another machine ([snapshots](snapshots.md)).

## Upgrades

- **unpackd** upgrades itself from a GitHub release, on regular Linux machines and on Flatcar:

  ```sh
  unpack machine upgrade --check                # each machine's version and the newer releases
  unpack machine upgrade NAME                   # one machine, to the newest release
  unpack machine upgrade --all --version X.Y.Z  # every machine, one at a time
  ```

  The machine downloads `unpackd_linux_<arch>.tar.gz` of the release and checks it against the release's
  `checksums.txt`. Then a transient systemd unit, outside unpackd's own unit and its sandbox, replaces the binary
  and restarts unpackd. If the new unpackd doesn't answer with its new version within 90 seconds, or restarts
  right after, the old binary goes back and the command says why. The old binary stays in
  `/var/lib/unpack/upgrade/unpackd.old`. Containers keep running; the machine's cluster DNS and API pause for a
  few seconds.

  On Flatcar, unpackd comes from a system extension: the machine downloads the release's
  `unpack-<version>-<arch>.raw` instead, checks it the same way, puts it in `/opt/extensions/unpack/`, points
  `/etc/extensions/unpack.raw` at it and runs `systemd-sysext refresh` before restarting unpackd. Rolling back
  points the link at the old image again. The old image is kept, and older ones are removed.

  `--all` goes one machine at a time, each once the one before is back, with the machine the CLI connects through
  last, and stops at the first failure. It skips machines that are down, already up to date, or can't upgrade
  themselves. Upgrades only go to newer versions. To find releases somewhere else, such as a mirror, start unpackd
  with `--release-url URL`: files at `URL/download/vX.Y.Z/`, and `URL/releases.json` listing them in the GitHub
  API's format.

  unpackd from before upgrades existed, and machines without systemd, upgrade by running `scripts/install.sh`
  again with `UNPACK_VERSION=X.Y.Z`. On Flatcar, unpackd from before Flatcar upgrades says it can't upgrade
  itself: update it once by hand, as [Flatcar nodes](flatcar.md#updates) shows.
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
