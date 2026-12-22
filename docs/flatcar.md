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

## Install a bare machine with an install code

Instead of filling in `node.bu` by hand, the cluster can install Flatcar on a bare machine by netboot or from a USB
stick, with nobody SSHing in. An **install code** such as `K7QM-2XRD` stands for a join key and the options of the machine's config;
the cluster builds the Ignition config from `node.bu` itself.

You need:
- the [join service](join-service.md) running on a machine the new machines can reach;
- the hook hostname set (`unpack hook host boot.example.com`), pointed at the cluster's machines. Every machine's
  Caddy serves the boot files on it, under `/boot/`, with its certificate;
- internet access from the new machine at boot: Flatcar's images come from Flatcar's release server, and unpackd's
  sysext image from the release the cluster runs.

```sh
unpack machine code create --name node-4                 # asks on the machine for the disk
unpack machine code create --disk /dev/nvme0n1 --wipe    # unattended: installs to that disk, even if it isn't empty
```

It prints the code, shown only once, and the iPXE line to boot with:

```
chain https://boot.example.com/boot/ipxe?code=K7QM-2XRD
```

Options: `--uses` (1 to 100), `--ttl`, `--channel` (stable, beta, alpha or lts), `--ssh-key FILE` for the `core`
user, `--ingress` to take ingress traffic on the detected public IP, and `--merge-ignition FILE` for more Ignition
config, such as a static network setup. The machine gets the unpackd version the cluster runs (the newest among its
machines), not the latest release.

### From a USB stick

`unpack machine installer-image` writes a UEFI disk image to put on a USB stick. It's the same for every machine
in the cluster and carries no code or key: the installer asks for the code.

```sh
unpack machine installer-image --arch amd64              # unpack-installer-<cluster>-amd64.img, about 450 MB
unpack machine installer-image --arch amd64 --kind net   # 8 MB
sudo dd if=unpack-installer-prod-amd64.img of=/dev/sdX bs=4M conv=fsync
```

- **full** (default): Flatcar's PXE kernel and initrd from the stable channel, checked against Flatcar's
  signatures, booted by systemd-boot (from Debian's `systemd-boot-efi` package, pinned by its checksum). The
  machine needs the network only once Linux runs.
- **net**: iPXE, which loads `https://<hostname>/boot/ipxe` like netboot. iPXE must be able to use the machine's
  network card through its firmware, and it comes from iPXE's own builds, fetched over HTTPS.

The boot menu has an entry for the screen (the default) and one for the serial console (`--serial` makes it the
default, for machines without a screen). Boot with UEFI, with Secure Boot turned off. Make a new image when the
hook hostname changes. Downloads are kept in the user's cache directory (`--cache-dir`). With a private CA,
`--installer-config URL` points the installer at an Ignition config of your own that trusts it.

### What the installer does

The iPXE script, or the USB stick, boots Flatcar's PXE image from the stable channel, in memory, with the
installer's config (`/boot/installer.ign`). On the primary console, the installer:

1. asks for the code, unless the iPXE line gave it;
2. fetches the machine's config (`/boot/config`) and shows the cluster's name to confirm;
3. lists the disks with their size, model and whether they hold data, never the USB stick it booted from, and
   asks which one. A disk with data must be confirmed by typing `wipe`. With `--disk`, it goes ahead on its own,
   but only on an empty disk unless `--wipe`;
4. runs `flatcar-install` with the chosen channel, which checks Flatcar's image against its signature, and
   reboots.

The machine then boots from the disk and joins, as described in [What happens on first boot](#what-happens-on-first-boot).
The installer reports its progress to the cluster: `unpack machine code ls` shows each code's state (waiting,
installing, joined, used up, expired or revoked), its last fetch and the installer's last report.

### Codes, keys and limits

- A code works while its join key does: until it's used up, revoked or expired. The same code reinstalls a machine
  whose install failed.
- Codes are kept in the cluster store sealed with the cluster key, under a hash of the code. The join string inside
  is deleted once the code can't be used any more. `unpack machine code rm ID` deletes a code and revokes its key.
- An address that sends 10 wrong codes in an hour is refused for the rest of the hour, by the machine it reached.
- The hook name `boot` is reserved for these files.
- Secure Boot isn't supported: turn it off in the machine's firmware.

## Updates

- **Flatcar** updates are downloaded but never applied automatically (`REBOOT_STRATEGY=off`). Reboot nodes
  yourself, one at a time, so the cluster keeps running. Until a node reboots, it doesn't get OS security
  fixes.
- **unpackd** upgrades its system extension image with `unpack machine upgrade`, or Upgrade in the console, as on
  other machines ([Operations](operations.md#upgrades)). It rolls back to the old image if the new unpackd doesn't
  come up. unpackd from before Flatcar upgrades can't do this: update such a node once by hand. Put the new
  `.raw` file in `/opt/extensions/unpack/`, point `/etc/extensions/unpack.raw` at it, then run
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
