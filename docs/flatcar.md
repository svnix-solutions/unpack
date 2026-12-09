# Flatcar nodes

[Flatcar Container Linux](https://www.flatcar.org) machines can join a cluster on their first boot with no
SSH step. `unpackd` is shipped as a [systemd-sysext](https://www.flatcar.org/docs/latest/provisioning/sysext/)
image, and the node is configured with one Butane file, [`flatcar/node.bu`](../flatcar/node.bu).

> The Flatcar flow is tested with [`test/e2e-flatcar.sh`](development.md#end-to-end-test-of-flatcar-nodes) on
> arm64 VMs, but not in CI and not on amd64 yet. Try it on a test machine first.

## Before you start

- A cluster with the [join service](join-service.md) running on a machine the nodes can reach.
- A release of Unpack. Each release has `unpack-VERSION-amd64.raw` and `unpack-VERSION-arm64.raw`, and their
  SHA-256 sums in `checksums.txt`.
- [`butane`](https://coreos.github.io/butane/) to turn the Butane file into an Ignition config
  (`brew install butane`, or the `quay.io/coreos/butane` container).

## 1. Create a join string

On the machine running the join service:

```sh
sudo unpackd join key create --url https://203.0.113.10:8443 --name node-1 --ttl 2h
```

It prints one line like `https://203.0.113.10:8443#PIN.SECRET`. Create one key per node: see
[Join service](join-service.md#keys) for why.

## 2. Fill in `node.bu`

Copy `flatcar/node.bu` and replace every `REPLACE_ME`:

| Field | Value |
|---|---|
| `ssh_authorized_keys` | Your public SSH key, for the `core` user |
| `/etc/unpack/join` contents | The join string from step 1 |
| `verification.hash` | `sha256-` followed by the sum of the `.raw` file from `checksums.txt` |

The file is written for **amd64** and version **0.1.1**. For another version or for arm64, change the
version and architecture in the three places they appear: the file path, the download URL and the link
target under `/etc/extensions`.

Then build the Ignition config:

```sh
butane --strict node.bu > node.ign
```

## 3. Boot the node

Provide `node.ign` the way your platform takes Ignition configs: as user-data on cloud providers, with
`flatcar-install -i node.ign` on bare metal, or through `-fw_cfg name=opt/org.flatcar-linux/config,file=node.ign`
on QEMU. See the [Flatcar provisioning docs](https://www.flatcar.org/docs/latest/installing/).

## What happens on first boot

1. Ignition downloads the sysext image, checks its hash and links it as `/etc/extensions/unpack.raw`.
   `systemd-sysext` merges it, so `unpackd` appears at `/usr/bin/unpackd`.
2. Docker is configured to use the containerd image store (`containerd-snapshotter`), which the image
   registry needs.
3. `unpack-user.service` creates the `unpack` user and group, and adds `core` to the group.
4. `unpack.socket` and `unpack.service` start the daemon, the same units as `scripts/install.sh` creates.
5. `unpack-join.service` runs `unpackd join agent`. It retries every 15 seconds until the join service
   answers, joins, deletes `/etc/unpack/join` and waits up to 5 minutes for the first sync. Because the file
   is gone, it doesn't run again on later boots.

Watch it from the node with `journalctl -u unpack-join -f`, and from your laptop with `unpack machine ls`.

The node only needs outgoing access to the join service and to one other machine's WireGuard port, so it can
be behind NAT. By default it takes no ingress traffic (`--public-ip none`). To make it an ingress node, change
the agent's `ExecStart` in `node.bu` to `unpackd join agent --public-ip auto`, or run
`unpack machine update NAME --public-ip IP` afterwards.

## Updates

- **Flatcar** updates are downloaded but never applied automatically (`REBOOT_STRATEGY=off`). Reboot nodes
  yourself, one at a time, so the cluster keeps running. Until a node reboots, it doesn't get OS security
  fixes.
- **unpackd** doesn't update itself on Flatcar. To update a node, put the new `.raw` file in
  `/opt/extensions/unpack/`, point `/etc/extensions/unpack.raw` at it, then run
  `sudo systemd-sysext refresh && sudo systemctl restart unpack`. Don't use `scripts/install.sh` on Flatcar:
  it installs to `/usr/local/bin`, which the Flatcar units don't use.

## Building the sysext image yourself

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o unpackd ./cmd/unpackd
flatcar/build-sysext.sh ./unpackd 0.1.1 amd64     # writes unpack-0.1.1-amd64.raw (needs mksquashfs)
```

The image's `extension-release` uses `ID=_any`, which is safe because `unpackd` is a static binary.

## Notes

- Switching an existing Docker installation to the containerd image store hides its current images and
  containers. `node.bu` is meant for new nodes.
- `live-restore` is left out of Docker's config on purpose: it can't be combined with Swarm mode.
