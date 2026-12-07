# Unpack

Turns Flatcar Linux machines into one container cluster. No Kubernetes, no control plane.
Machines boot, join by themselves and run your Docker Compose apps.

> Early development. Not ready for production.

- **`unpackd`** runs on every machine: WireGuard mesh, DNS, HTTPS ingress, image registry, joining.
- **`unpack`** is the CLI you deploy with.

## Different from Uncloud

- Flatcar nodes install from one config file and join on first boot, also behind NAT
- Containers can't reach the image registry
- No hosted services: Hub and `uncld.dev` domains are removed

## Start a cluster

Needs a release. On a VPS with a public IP (open TCP 80, 443, 8443 and UDP 51820):

    unpack machine init root@VPS_IP -n edge-1 --version 0.1.0
    unpack caddy deploy --machine edge-1
    scp scripts/unpack-join-server.service root@VPS_IP:/etc/systemd/system/
    ssh root@VPS_IP systemctl enable --now unpack-join-server
    ssh root@VPS_IP unpackd join key create --url https://VPS_IP:8443 --name node-1

Put the printed join string in `flatcar/node.bu`, then install Flatcar with it:

    butane --strict flatcar/node.bu > node.ign

Deploy with `unpack deploy` in a folder with a `compose.yaml`.

## Credits

Unpack is built on [Uncloud](https://github.com/psviderski/uncloud) by Pasha Sviderski and
contributors. Most of the core is their work. Thank you. See [NOTICE](NOTICE).

Licensed under [Apache 2.0](LICENSE).
