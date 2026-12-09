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

## Tests

| Test | Runs on | Command |
|---|---|---|
| Unit tests | Any OS | `go test ./...` |
| Vet | Any OS | `GOOS=linux go vet ./...` |
| Join e2e: the join service and agent against simulated daemons built from the real `.proto` files | Linux or macOS, Python 3 | `pip install grpcio grpcio-tools && go build -o /tmp/unpackd ./cmd/unpackd && python3 test/join_e2e.py /tmp/unpackd join` |
| Smoke: the real daemon on one machine, DNS, an app and the registry lockdown | A throwaway Linux machine with Docker, sudo and sshd | `test/smoke.sh DIR_WITH_LINUX_BINARIES` |
| End to end on three VMs | macOS or Linux with [Lima](https://lima-vm.io) | `test/e2e-lima.sh` |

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
6. The registry accepts machines and blocks local and remote containers.
7. Spent join keys get 403, a bogus key gets 401.
8. `systemctl stop unpack-join-server` finishes in under 10 seconds.

It prints `PASS` or `FAIL` per check and exits non-zero on failure; the logs are in the folder it prints at
the start.

Not covered yet: Flatcar provisioning and joining from behind NAT.

## CI

[`.github/workflows/ci.yml`](../.github/workflows/ci.yml) runs on pushes to `main`, tags and pull requests:

- **build** (Ubuntu): checks `go.mod` is tidy, builds `unpack` and `unpackd` for linux amd64 and arm64, builds
  the Flatcar sysext images, then runs vet, the join e2e test, unit tests and the smoke test.
- **macos**: builds the macOS CLI for arm64 and amd64.
- **release**: on a `v*` tag, publishes the archives, sysext images and `checksums.txt` as a GitHub release.

## Releasing

```sh
git tag v0.1.0
git push origin v0.1.0
```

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
