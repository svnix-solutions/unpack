# Volume snapshots

A snapshot copies a local Docker volume to one encrypted file. The machine that holds the volume takes it and sends
it to a target (S3-compatible storage or an SFTP server) or streams it back to you. Schedules take snapshots without
you: the volume's machine runs them. A restore unpacks a snapshot into a new volume on any machine, or over an
existing volume.

## The snapshot file

A snapshot is a tar of the volume's contents, compressed with zstd and encrypted with [age](https://age-encryption.org)
to the cluster's public key. It's written in one pass, with nothing staged on the machine's disk. You can restore it
without Unpack:

```sh
age -d -i key.txt FILE.tar.zst.age | zstd -d | sudo tar -x -C /restore/here
```

The tar keeps:
- **files, directories, symlinks and hard links**, including the volume's own directory;
- **numeric owners, modes and modification times**.

It leaves out:
- **sockets**;
- **extended attributes and ACLs**;
- **device files and FIFOs**, which are stored but not restored.

Every snapshot is a full copy.

On a target, the file goes to `<prefix>/<machine>/<volume>/<time>.tar.zst.age`. Beside it sits `<same>.json`, an
unencrypted manifest:
- the volume, machine and services;
- the time, the file's size and SHA-256, and the bytes of files in the volume;
- the consistency mode, the public key it's encrypted to, and the `unpackd` version.

## The key

Machines encrypt to an age public key stored in the cluster store, so every machine has it, including ones that
join later. They never hold the private key: a stolen machine or bucket can't read snapshots. A restore sends the
private key along with the request. The machine uses it in memory only.

```sh
unpack snapshot key generate -o snapshot-key.txt   # writes the private key; sets the public key
unpack snapshot key set age1...                    # or use a key pair you made with age-keygen
unpack snapshot key show
```

**Keep the private key safe and off the cluster.** Without it, no snapshot can be restored. A new key applies to new
snapshots; older ones still need the old key.

## Targets

A target is an S3-compatible bucket (AWS S3, Cloudflare R2, Backblaze B2, MinIO, RustFS and others) or a directory on
an SFTP server.

```sh
S3_SECRET_ACCESS_KEY=... unpack snapshot target add offsite \
  --endpoint s3.eu-central-1.amazonaws.com --region eu-central-1 --bucket my-backups --prefix unpack/prod \
  --access-key-id AKIA...
unpack snapshot target ls
unpack snapshot target rm offsite   # the snapshots stay in the bucket
```

Targets are stored in the cluster store with their credentials sealed with the cluster key (see
[Secrets](secrets.md#credentials-the-cluster-already-keeps)), so every machine can upload. Give them a
key that can only read, write, list and delete under the prefix. Bucket lifecycle rules can expire old snapshots;
Unpack keeps them until you delete them.

Uploads are multipart, 32 MiB at a time, so the largest snapshot is about 320 GB.

**SFTP:**

```sh
unpack snapshot target add-sftp box --host backup.example.com --user unpack --path /srv/backups/prod \
  --key-file ~/.ssh/unpack_backup        # or SFTP_PASSWORD=... instead of --key-file
```

- Adding a target connects from a machine first: the directory must be writable, and the server's **host key is
  pinned**. Later connections fail if the server shows another key; add the target again to pin a new one.
- The private key must be unencrypted. Give the target a user that can only reach its directory.
- A relative `--path` starts at the user's login directory.
- Files are written as `<name>.part` and renamed when complete, so a failed upload never looks like a snapshot.
- Each operation opens its own connection. Files go to `<path>/<machine>/<volume>/<time>.tar.zst.age`, with the
  manifest beside them, as on S3.

A target a schedule uses can't be removed until the schedule is removed or changed.

## Taking a snapshot

```sh
unpack snapshot create pgdata --target offsite --mode stop
unpack snapshot create pgdata --target offsite --mode live \
  --before 'db: pg_dump -U postgres -f /var/lib/postgresql/data/dump.sql' \
  --after 'db: rm /var/lib/postgresql/data/dump.sql'
unpack snapshot create pgdata --mode stop -o pgdata.tar.zst.age   # to a file instead
```

| Mode | What happens |
|---|---|
| `stop` | The running containers on the machine that mount the volume are stopped, the volume is copied, and they're started again, even if the copy fails. They're down for as long as the copy and upload take. |
| `live` | The volume is copied while the containers run. Files that change during the copy may be inconsistent: use `--before` to dump a database to a file first. |

**Hooks:**
- `--before` and `--after` run `sh -c COMMAND` in a container on the volume's machine. Name the container, or a
  service: then one of the service's running containers on that machine is used, which keeps a schedule working
  after a redeploy renames the containers.
- A failed `--before` aborts the snapshot, before anything is stopped.
- A failed `--after` is reported, and the snapshot is kept.
- Each hook may run for 5 minutes (`--hook-timeout`). Its output goes to the snapshot's log.

Only one snapshot or restore of a volume runs at a time on a machine.

Only plain local volumes can be snapshotted. Volumes with driver options, such as an NFS mount, can't be, and
neither can bind mounts or tmpfs.

## Schedules

```sh
unpack snapshot schedule add pgdata --target offsite --cron '0 3 * * *' --tz Europe/Berlin --mode live \
  --before 'db: pg_dump -U postgres -f /var/lib/postgresql/data/dump.sql'
unpack snapshot schedule ls                # with the next run of each
unpack snapshot schedule add pgdata --id ID --target offsite --cron '@daily'   # change one
unpack snapshot schedule rm ID
unpack snapshot runs [VOLUME] [-m MACHINE] [--logs]
```

- **Who runs it:** the machine that holds the volume. Schedules live in the cluster store and every machine checks
  its own every 10 seconds, so they run with no client or console connected, and changes need no restart.
- **When:** `--cron` takes five fields (minute, hour, day of month, month, day of week) or `@hourly`, `@daily`,
  `@weekly` or `@monthly`, in the `--tz` time zone (IANA names; UTC by default). Daylight saving follows the zone.
  Seconds and `@every` aren't supported.
- **Several per volume:** for example hourly to a nearby target and daily to an offsite one.
- **One at a time:** only one snapshot or restore of a volume runs at once on its machine. A run due while another is
  going is **skipped**, and the skip is recorded with the reason. It isn't retried.
- **Missed runs:** if the machine was down or `unpackd` was stopped when runs were due, the schedule runs **once**
  when it's back, marked as a catch-up, however many times it missed.
- **Changes:** a new or changed schedule only runs at times after the change, so it never runs straight away.

**Run history** is kept on each machine in `snapshots.db` in its data directory: when each run was due and ran, its
result, the snapshot's key and size, and its log (the last 64 KiB). Each schedule keeps its last 200 runs, for up to
90 days. A run going when `unpackd` stopped is marked interrupted, and isn't run again. Removing a schedule keeps
its runs until they age out. `snapshots.db` can be deleted while `unpackd` is stopped: only the history is lost,
and each schedule then waits for its next time.

## Listing and deleting

```sh
unpack snapshot ls --target offsite [VOLUME] [-m MACHINE]
unpack snapshot rm --target offsite KEY
```

The list is built from the manifests on the target, so it shows snapshots from every machine, including ones that
have left the cluster.

## Restoring

```sh
# Into a new volume, on any machine: it must not exist yet.
unpack snapshot restore pgdata-copy -m node-2 --target offsite --key unpack/prod/node-1/pgdata/... \
  --identity snapshot-key.txt
# Over an existing volume.
unpack snapshot restore pgdata --replace --target offsite --key ... --identity snapshot-key.txt
# From a file.
unpack snapshot restore pgdata-copy -m node-2 -i pgdata.tar.zst.age --identity snapshot-key.txt
```

**Into a new volume:** the volume is created, labelled `unpack.snapshot.restored-from` with where the snapshot came
from, and filled. If anything fails, it's removed. This also moves a volume to another machine.

**Over an existing volume**, with `--replace`:
1. The snapshot is unpacked into a temporary volume, `<name>-restore-<random>`, and its SHA-256 is checked.
2. The running containers that mount the volume are stopped.
3. The two volumes' directories are swapped by renaming them, which is instant.
4. The containers are started again.
5. The temporary volume, which now holds the old contents, is removed.

If anything fails before the swap, the volume is untouched and nothing was stopped.

A snapshot from a target is checked against the SHA-256 in its manifest. A file can be checked with `--sha256`. age
also detects any change to, or truncation of, the encrypted file.

## Cost

| | 1 GB of random data, Lima VMs (2 CPUs, 2 GB), target on another VM |
|---|---|
| Snapshot | About 5 s, about 200 MB/s |
| Restore into a new volume | About 2 s |
| `unpackd` memory during a snapshot | About 66 MB more, mostly the upload's part buffer |

Database files usually compress well: a 47 MB Postgres data directory made a 6.8 MB snapshot.

## API

The `Snapshots` service is in [`api/pb/snapshots.proto`](../api/pb/snapshots.proto). `pkg/client` wraps it:
- `SnapshotVolume` and `RestoreVolume`;
- `ListSnapshots` and `DeleteSnapshot`;
- `SnapshotSettings`, `SetSnapshotPublicKey`, `PutSnapshotTarget`, `TestSnapshotTarget` and `DeleteSnapshotTarget`;
- `ListSnapshotSchedules`, `PutSnapshotSchedule`, `DeleteSnapshotSchedule` and `ListSnapshotRuns`.

`Snapshot`, `Restore` and `ListRuns` go to the volume's machine (`machines` metadata with one machine). The other
calls work on any machine. `GetSettings` never returns targets' secrets; `PutTarget` with an empty secret keeps the
stored one, and an SFTP target without a host key keeps the stored one for the same host and port, or pins the key
the server shows. `TestTarget` checks a target without storing it, and returns an SFTP server's host key and its
fingerprint. `PutSchedule` takes the machine by ID, or by name or ID in `machine_name`, and returns the schedule with
its next five runs.
