# Development

## Build

Go 1.26 or newer.

```sh
go build ./...
go build -o unpack ./cmd/unpack
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o out/arm64/unpackd ./cmd/unpackd
```

`unpackd` runs only on Linux (it needs systemd, WireGuard and iptables). The CLI builds for Linux and macOS;
on macOS it needs cgo, so build it on a Mac. Set the version with
`-ldflags "-X github.com/svnix-solutions/unpack/internal/version.version=X.Y.Z"`; without it the version is
`999.0.0-dev`.

## Protobuf

The gRPC APIs are defined in `api/pb/*.proto` and `pkg/distlock/grpc/lease.proto`. The generated `*.pb.go` files
are checked in. After changing a `.proto` file, regenerate them:

```sh
make proto
```

The first run installs `buf`, `protoc-gen-go` and `protoc-gen-go-grpc` at pinned versions into `.tools/`, so
everyone gets the same output. `buf.yaml` sets the import roots (the repo root, and `api/pb/vendor` for
`google/rpc/status.proto`). `buf.gen.yaml` sets the plugins. CI runs `make proto-check`, which fails if the
checked-in code doesn't match the `.proto` files.

## Tests

| Test | Runs on | Command |
|---|---|---|
| Unit tests | Any OS. The tests that run Corrosion need Docker; without it they're skipped with a message (in CI, where `CI` is set, they fail instead) | `go test ./...` |
| Vet | Any OS | `GOOS=linux go vet ./...` |
| Join e2e: the join service and agent against simulated daemons built from the real `.proto` files | Linux or macOS, Python 3 | `pip install grpcio grpcio-tools && go build -o /tmp/unpackd ./cmd/unpackd && python3 test/join_e2e.py /tmp/unpackd join` |
| Smoke: the real daemon on one machine, DNS, an app and the registry lockdown | A throwaway Linux machine with Docker, sudo and sshd | `test/smoke.sh DIR_WITH_LINUX_BINARIES` |
| End to end on three VMs | macOS or Linux with [Lima](https://lima-vm.io) | `test/e2e-lima.sh` |
| Flatcar nodes end to end on two VMs | Apple Silicon Mac with QEMU | `test/e2e-flatcar.sh` |

`smoke.sh` changes the machine it runs on (creates a user, starts the daemon), so only run it on a throwaway
machine or VM. It expects your user to be able to run `docker` without `sudo`.

### End-to-end test on Lima

`test/e2e-lima.sh` is the most complete test. It needs Lima, Go and about 6 GB of free memory, and takes
about 10 minutes:

```sh
brew install lima go
test/e2e-lima.sh                  # KEEP_VMS=1 to keep the VMs afterwards
```

It builds Linux binaries for your CPU, creates three fresh Ubuntu VMs (`unpack-edge`, `unpack-node1`,
`unpack-node2`, deleting old ones with those names) on a shared network, and checks:

1. The join e2e test passes and leaves no process behind.
2. The smoke test passes on `unpack-edge`, which creates the cluster.
3. Both nodes join through the real join service, sync and delete their join files.
4. An app with three replicas runs across the machines and DNS reaches every replica.
5. Image push reaches all nodes.
6. A build through the cluster API clones a repository over ssh from `unpack-node1` with a deploy key, builds it
   on `unpack-edge` and pushes it to `node-1`, where it runs; a pinned host key works and a wrong one fails.
7. The registry accepts machines and blocks local and remote containers.
8. Spent join keys get 403, a bogus key gets 401.
9. `systemctl stop unpack-join-server` finishes in under 10 seconds.

It prints `PASS` or `FAIL` per check and exits non-zero on failure; the logs are in the folder it prints at
the start.

Not covered: Flatcar (see the next section) and joining from behind NAT, which neither test covers.

### End-to-end test of Flatcar nodes

`test/e2e-flatcar.sh` checks that [`flatcar/node.bu`](../flatcar/node.bu) works: that a Flatcar machine
provisioned from it joins the cluster by itself and keeps working after a reboot. Then it installs a bare machine
by netboot and from a USB installer image, with install codes, and upgrades unpackd through its sysext image.
It runs on an Apple Silicon Mac, needs about 6 GB of free memory and takes about
35 minutes (plus a one-time download of the Flatcar images, about 1.3 GB, and each run's two installs download
Flatcar's disk image, about 500 MB each):

```sh
brew install qemu butane squashfs go
test/e2e-flatcar.sh               # KEEP_VMS=1 to keep the VMs afterwards
```

It builds `unpackd` and its sysext image from your checkout, serves the image on `127.0.0.1:18000`, and boots
two Flatcar arm64 VMs with QEMU:

| VM | Ignition config | Role |
|---|---|---|
| `fc-edge` | `node.bu` without the join file and agent, plus the join service from `scripts/unpack-join-server.service` | The cluster is created on it from your Mac with `unpack machine init core@... --no-install` |
| `fc-node` | `node.bu` as shipped, with a join string from `fc-edge` | Must join by itself on first boot |

Both configs are generated from `node.bu` at run time, so the test always checks the current file. Only three
things differ: arm64 instead of amd64, the image URL (no release is needed), and a test-only network link
between the VMs (`192.168.200.1` and `.2`). Each VM also has NAT access to the internet through QEMU.

It checks:

1. `fc-edge` boots from Ignition: `unpackd` comes from the sysext, the units are active and `core` is in the
   `unpack` group.
2. The cluster can be created over SSH as the non-root `core` user.
3. `fc-node` joins by itself, syncs and deletes its join file; both machines are `Up` with a WireGuard
   handshake.
4. A service gets a replica on each machine and DNS reaches both.
5. Image push into a Flatcar node's containerd image store.
6. The registry accepts machines and blocks containers.
7. After `fc-node` reboots, the sysext merges again, `unpackd` and the containers come back, and the join agent
   doesn't run again.
8. Spent and bogus join keys are refused, and the join service stops cleanly.
9. Install codes: with Caddy, a certificate from a test CA and the hook hostname `boot.fc.test`, a third VM,
   `fc-pxe`, takes `fc-node`'s place on the link at `192.168.200.3`. It boots Flatcar's PXE kernel with the
   arguments of the cluster's `/boot/ipxe` script; its live system gets the cluster's `installer.ign`, plus the
   link's address, the hostname and the test CA (test only). With a code that names a disk with data but doesn't
   allow wiping, the installer refuses and reports it. With one that does, it installs Flatcar, the VM boots from
   the disk with the code's SSH key and merged network config, and joins with the cluster's unpackd version. The
   used code is then refused.
10. USB installer image: `unpack machine installer-image` writes the full image (with `--serial` and, test only,
    `--installer-config` pointing at the test's installer config) and the net image. The net image's iPXE runs
    and loads the cluster's `/boot/ipxe`. `fc-pxe` then boots the full image as a USB stick: systemd-boot shows
    the menu, the installer asks for a code without a disk, which is typed on the serial console, shows the
    cluster's name, lists the disks without the stick, and asks for `wipe` for the disk with data. It installs
    Flatcar, and the machine boots from its disk and joins as `fc-usb-1`.
11. Upgrades: the Mac's release server gets releases `99.0.0` (this build) and `98.0.0`, whose `unpackd` reports
    its version but never starts, as sysext images with checksums. `fc-edge` lists both. Upgrading to `98.0.0`
    rolls back to the old image; upgrading to the newest points `/etc/extensions/unpack.raw` at `99.0.0`'s image,
    keeps the old one, removes the broken one, and leaves `fc-edge`'s containers running. After a reboot,
    `fc-edge` still runs `99.0.0`.

The Flatcar images are cached in `out/flatcar-cache`; set `FLATCAR_VERSION=4757.2.4` to test a specific release.
To look around, run with `KEEP_VMS=1` and use `ssh -p 2221` (`fc-edge`), `-p 2222` (`fc-node`) or `-p 2223`
(`fc-pxe`, once installed) with the key
in the work folder the script prints, as user `core`.

Notes for running Flatcar under QEMU on a Mac:

- Flatcar's own arm64 UEFI firmware hangs under Apple's hypervisor. The script uses QEMU's edk2 firmware from
  Homebrew instead (`FIRMWARE` to override).
- The Ignition config is passed with `-fw_cfg name=opt/org.flatcar-linux/config,file=...`.
- The two VMs are linked with a QEMU `dgram` network on `127.0.0.1` ports 12001 and 12002.
- Each VM also offers QEMU's NAT addresses, which are the same on both VMs, and your public IP as WireGuard
  endpoints. `unpackd` skips addresses that are its own and tries the others in turn until a handshake works,
  which takes up to about a minute. Until then, long requests between the machines, such as an image pull
  during `unpack run`, can fail with `connection reset by peer`, so the test waits for the mesh to settle on
  the private link before it deploys anything.

## CI

[`.github/workflows/ci.yml`](../.github/workflows/ci.yml) runs on pushes to `main`, tags and pull requests:

- **build** (Ubuntu): checks `go.mod` is tidy and the generated protobuf code is current, builds `unpack` and `unpackd` for linux amd64 and arm64, builds
  the Flatcar sysext images, then runs vet, the join e2e test, unit tests and the smoke test.
- **macos**: builds the macOS CLI for arm64 and amd64.
- **release**: on a `v*` tag, publishes the archives, sysext images and `checksums.txt` as a GitHub release.

## Releasing

```sh
git tag -a v0.1.1 -m "Unpack 0.1.1"
git push origin v0.1.1
```

Once the release is published, update the version in [`flatcar/node.bu`](../flatcar/node.bu) (the file path,
the download URL and the link target) and in the version noted in [flatcar.md](flatcar.md), so new Flatcar nodes
get the new release. `test/e2e-flatcar.sh` reads the version from `node.bu`.

The release contains:

| File | Contents |
|---|---|
| `unpack_linux_{amd64,arm64}.tar.gz` | CLI for Linux |
| `unpack_macos_{arm64,amd64}.tar.gz` | CLI for macOS |
| `unpackd_linux_{amd64,arm64}.tar.gz` | Daemon, used by `scripts/install.sh` |
| `unpack-VERSION-{amd64,arm64}.raw` | Daemon as a Flatcar sysext image |
| `checksums.txt` | SHA-256 sums of all files |

`unpack machine init` and `machine add` install the latest release unless `--version` is given, so publish a
release before using them.

## Code map

See [Architecture](architecture.md#source-layout). When changing:

- **The join flow** (`internal/join`): it talks to `unpackd` with a small hand-written gRPC client and
  protobuf encoder (`daemon.go`, `proto.go`). If you change a message it uses in `api/pb/*.proto`, update the
  field numbers there too; `test/join_e2e.py` catches mismatches because it uses the real `.proto` files.
- **The daemon's API**: keep compatibility with API version 0.22.0 (`internal/grpcversion`); clients built for
  Uncloud, such as the Caddy storage module, check it.
- **Firewall rules** (`internal/machine/firewall`): run the smoke test or the Lima test, which check the
  registry lockdown.
