# Metrics

Every machine samples its own resource usage every 15 seconds: the machine, its filesystems and its running
containers. Each machine keeps its own history in a local database and serves it over the `Metrics` gRPC service.
No extra service runs for this, and metrics aren't copied between machines.

This is separate from the Prometheus `/metrics` endpoint that `unpackd` serves on port 51090 of its cluster address.
That endpoint reports `unpackd`'s own Go runtime internals, not the machine's resource usage.

## What's collected

| Metric | Machine | Container | Filesystem | Unit | From |
|---|:-:|:-:|:-:|---|---|
| `cpu_used` | ✓ | ✓ | | cores busy, e.g. 1.5 | `/proc/stat`; cgroup `cpu.stat` |
| `cpu_count` | ✓ | | | CPUs | `/proc/stat` |
| `load1`, `load5`, `load15` | ✓ | | | load average | `/proc/loadavg` |
| `mem_used` | ✓ | ✓ | | bytes | `/proc/meminfo` (total minus available); cgroup `memory.current` minus `inactive_file`, like `docker stats` |
| `mem_total`, `mem_available` | ✓ | | | bytes | `/proc/meminfo` |
| `mem_limit` | | ✓ | | bytes, missing without a limit | cgroup `memory.max` |
| `swap_used`, `swap_total` | ✓ | | | bytes | `/proc/meminfo` |
| `disk_read`, `disk_write` | ✓ | ✓ | | bytes per second | `/proc/diskstats` (whole disks only); cgroup `io.stat` |
| `net_rx`, `net_tx` | ✓ | ✓ | | bytes per second | `/proc/net/dev`; the container's `/proc/<pid>/net/dev` |
| `wg_rx`, `wg_tx` | ✓ | | | bytes per second | the `unpack` WireGuard interface |
| `fs_used`, `fs_total`, `fs_avail` | | | ✓ | bytes | `statfs` |
| `restarts` | | ✓ | | count | Docker |
| `health` | | ✓ | | 0 none, 1 starting, 2 healthy, 3 unhealthy | Docker healthcheck |

Some values are missing on purpose:
- **Machine network** leaves out loopback, Docker bridges, `veth` interfaces and WireGuard, so container and cluster
  traffic isn't counted twice.
- **Disk I/O** counts whole disks only. Partitions, device mapper, RAID and loop devices are left out, for the same
  reason.
- **A container on the host network** has no network values, since they'd be the machine's.
- **Rates need two samples.** The first sample after `unpackd` starts has none, nor does the first after a container
  restarts. A counter that went backwards gives no rate either.

**Filesystems** are `/`, Docker's data root and `/var/lib/unpack`. A filesystem holding more than one of them is
reported once, under the first. Sizes of single volumes aren't reported.

**Containers** are every running container on the machine, including Unpack's own Corrosion. Containers of a service
carry its ID and name.

**cgroup v1:** container metrics need cgroup v2, the default on Flatcar, Ubuntu 22.04+ and Debian 12+. On a cgroup
v1 machine the machine and its filesystems are still reported. Container metrics are missing, and `Current` says
why in `containers_unavailable`.

## History

Each machine keeps two tables in `/var/lib/unpack/metrics.db`:
- **Samples**, every 15 seconds.
- **Minutes**, one row per minute per entity, with the average and the maximum of each metric. The maximum is
  left out for values that don't change within a minute: `cpu_count`, `mem_total`, `mem_limit`, `swap_total`,
  `fs_total` and `restarts`. For `health`, the maximum is the worst state in the minute.

Byte and count values are stored as whole numbers.

**Retention** is one setting for the whole cluster, stored in the cluster store, so machines that join later use
it too.

| | Default | Bounds |
|---|---|---|
| Samples | 6 hours | 1 to 24 hours |
| Minutes | 7 days | 1 to 30 days, and not shorter than samples |

Every machine rereads the setting each minute, and drops older rows. Until a machine is in a cluster, it uses the
default.

**Size:** about 1.6 KB per sample row and 2.5 KB per minute row for every 25 entities.

| Machine with 40 containers | Disk |
|---|---|
| Default retention | about 50 MB |
| Longest retention (24 hours of samples and 30 days of minutes) | about 205 MB |

Removed containers keep their history until it ages out. The database is disposable: deleting it while `unpackd`
is stopped loses only metrics.

**Cost:** on a 2-CPU test VM, all of `unpackd` used under 0.2 % of one core with the collector running.

## API

The `Metrics` service is in [`api/pb/metrics.proto`](../api/pb/metrics.proto). `pkg/client` wraps it:
`CurrentMetrics`, `QueryMetrics`, `MetricsRetention` and `SetMetricsRetention`.

| Call | What |
|---|---|
| `Current` | The latest sample of the machine, its filesystems and its containers, with each container's Docker health status |
| `Query` | History in a time range for chosen entities (by ID or service ID) and metrics, at sample or minute resolution. `AUTO` picks samples when the range starts within the sample retention. Values come as columns, with NaN for gaps. |
| `GetRetention`, `SetRetention` | Read or change the cluster-wide retention. `SetRetention` refuses values outside the bounds with `InvalidArgument`. |

`Current` and `Query` can go to many machines at once through the cluster proxy (`machines` metadata). Each
machine answers for itself, and a machine that's down answers with an error in its metadata.

Entity IDs:
- `machine` for the machine itself;
- `fs:` and the path for a filesystem;
- the container ID for a container.

The CLI has no metrics commands yet.

## Code

| What | Where |
|---|---|
| Collector, `/proc` and cgroup parsing | `internal/machine/stats/collector.go`, `procfs.go`, `cgroup.go` |
| Database, rollups, trimming | `internal/machine/stats/db.go` |
| Retention setting | `internal/machine/stats/retention.go` |
| Sampling loop and gRPC service | `internal/machine/stats/service.go` |
| Wiring into `unpackd` | `internal/machine/machine.go` |
| Client | `pkg/client/metrics.go` |
| End-to-end check | `test/metrics_api.py`, run by `test/e2e-lima.sh` |
