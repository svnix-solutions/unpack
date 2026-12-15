# Deploying apps

Unpack deploys standard [Compose files](https://compose-spec.io) with `unpack deploy`, plus a few `x-`
extensions for things Compose doesn't cover. One-off services can also be started with `unpack run`.

```sh
unpack deploy                      # compose.yaml in the current folder
unpack deploy -f base.yaml -f prod.yaml
unpack deploy web api              # only some services
unpack deploy -y                   # no confirmation, for CI
```

`deploy` shows a plan of what it will create, update or remove, and applies it as a rolling update: new
containers start and pass their health checks before old ones stop. `--skip-health` skips that wait, and
`--recreate` replaces containers even if nothing changed.

## Replicas and placement

```yaml
services:
  api:
    image: myorg/api:1.4
    deploy:
      replicas: 3            # spread across machines
  agent:
    image: myorg/agent:2.0
    deploy:
      mode: global           # one container on every machine
  db:
    image: postgres:17
    x-machines: [db-1]       # only on these machines
```

The scheduler also respects resource reservations (`deploy.resources.reservations`, `mem_reservation`) and
places containers that use a volume on the machine that has it.

## Ingress

Publish HTTP services through Caddy with `x-ports` (instead of Compose `ports`):

```yaml
services:
  web:
    image: myorg/web
    x-ports:
      - app.example.com:8080/https    # https://app.example.com → container port 8080
      - 8000/http                     # http on <service>.<cluster domain>
```

Formats:

| Spec | Meaning |
|---|---|
| `[hostname:]container_port/https` | HTTPS through Caddy, with an automatic certificate |
| `[hostname:]container_port/http` | Plain HTTP through Caddy |
| `[host_ip:]host_port:container_port[/tcp\|udp]@host` | Bind a port directly on the machine running the container, like Docker `-p` |

Without a hostname, Unpack uses `<service>.<cluster domain>`. A cluster domain must be set for that:

```sh
unpack dns set apps.example.com
```

and a wildcard DNS record `*.apps.example.com` must point at your ingress machines. Unpack does not manage
external DNS records. `unpack dns show` prints the current domain.

For full control of Caddy, give a Caddyfile snippet instead of `x-ports` (the two can't be combined):

```yaml
services:
  web:
    image: myorg/web
    x-caddy: |
      app.example.com {
        reverse_proxy {{ upstreams 8080 }}
      }
```

`unpack caddy config` shows the configuration Caddy runs with; `unpack caddy logs` shows its logs. `unpack caddy cert status` shows the
certificate each machine serves for each hostname and the last error getting one; `unpack caddy tls set` chooses
the CA and the ACME email. See [Certificates and TLS](tls.md).

## Service discovery

Containers reach each other by name on the `unpack` network: `http://api.internal:8080` resolves to all
healthy `api` containers on any machine (DNS round-robin). Services don't need published ports to talk to
each other.

Service names are cluster-wide. To deploy one Compose file more than once on a cluster, such as an app's staging
and production, a tool built on Unpack's Go packages can scope its project with `compose.ScopeProject`: each
service is named `<project>-<service>` (`shop-staging-db`), and each named volume `<project>-<volume>`. Volumes that
are `external` or have a `name` are shared and keep it. The services' containers still reach each other by the names
in the file: a query for `db` or `db.internal` from a container of `shop-staging` answers with `shop-staging-db`,
and falls back to a service of the cluster called `db` when the project has none. Other containers reach the
service by its full name. The scope is written into the file as `x-unpack-scope`, so redeploying the rendered file
keeps it; it's set by Unpack, not by hand.

## Images

- **Public or private registries:** use `image:` as usual. Machines pull the image themselves.
- **Local images:** `unpack image push myapp:latest` uploads an image from your Docker to every machine (or
  `-m machine1,machine2`), sending only missing layers.
- **Builds:** services with `build:` are built with your local Docker during `unpack deploy` and pushed to the
  machines. Use `--no-build`, `--no-cache`, `--build-arg` and `--build-pull` to control it, or `unpack build`
  to build only.
- **Builds on a machine, from git:** the `Build` service of the cluster API (`api/pb/build.proto`) builds an
  image from a git repository on a machine you choose, then pushes it to other machines. See
  [Building from git](#building-from-git).

`unpack images` lists images on each machine; `unpack image rm` removes them.

### Building from git

Tools such as the web console build without a laptop: `BuildImage`, sent to one machine (`machine: NAME`),
clones a repository, builds it with that machine's Docker (BuildKit), and pushes the image to the machines in
`push_machine_ids` through their embedded registry. Go clients call `BuildImage` on `pkg/client`'s `Client`.

| Setting | |
|---|---|
| Repository | `https://host/path` or `ssh://user@host/path` (or `user@host:path`). No `http://`, `git://` or local paths |
| Credentials | A token for https, or a private key (a read-only deploy key) for ssh. Held in memory for the build only |
| Host key | For ssh: the trusted keys in `known_hosts` format. If none are given, the server's key is trusted and returned in the result, to pin for the next build |
| Ref | A branch, tag or full commit SHA; the default branch if empty |
| Context and Dockerfile | Relative to the repository and the context, and they can't leave the repository, symlinks included. `.dockerignore` applies |
| Image | A name without a tag. It's tagged with the first 12 characters of the commit, and with an optional extra tag such as `latest` |

The machine streams the build log while it works, and ends with the commit, the image ID and the tags. It runs
one build at a time (`ResourceExhausted` for another), stops after the timeout (30 minutes by default, at most
3 hours), and stops the build if the call is cancelled. The checkout is deleted afterwards; Docker's build cache
stays on the machine. Pushing needs Docker's containerd image store on the receiving machines, like
`unpack image push`.

### Reading files from git

`FetchFiles`, on the same service, reads files from a repository at a ref without building, for example a Compose
file to deploy. It takes the same repository, credentials, host key and ref as `BuildImage`, and returns the
commit the ref resolved to, each file, and for ssh the server's host key. The machine clones without a working tree
and deletes the clone afterwards. It doesn't wait for a build that's running on the machine.

- At most 32 files, 1 MiB each and 3 MiB in all, and 2 minutes by default (at most 10).
- Paths are relative to the repository root. A symlink is followed, in directories too, while it stays in the
  repository. A missing file fails with `NotFound` naming it.

From a shell, `unpack repo fetch` does the same:

```sh
unpack repo fetch ssh://git@git.example.com/shop.git compose.yaml deploy/compose.prod.yaml \
  --ref v1.2.0 -i deploy_key --known-hosts known_hosts -o fetched
```

## Volumes

Named volumes live on one machine. Create them first, or let `deploy` create them where the container is
placed:

```sh
unpack volume create pgdata -m db-1
unpack volume ls
```

Containers that use a volume run on the machine that has it, so pin stateful services with `x-machines` or a
pre-created volume.

## Secrets

Store secrets in the cluster with `unpack secret set` and declare them with `external: true`. Services get them as
files under `/run/secrets` or as environment variables, and the machines read them, so containers start again
without a client. See [Secrets](secrets.md).

The CLI can also resolve a secret when you deploy, from your shell, a file or a command. Reference these in
environment variables as `secret://NAME`, so the value never needs to be in the Compose file:

```yaml
secrets:
  db_password:
    environment: DB_PASSWORD           # from your shell environment
  api_token:
    file: ./api-token.txt              # from a file
  signing_key:
    x-command: op read op://prod/signing/key   # from a command's output (1 minute timeout)

services:
  api:
    image: myorg/api
    environment:
      DB_PASSWORD: secret://db_password
```

## Pre-deploy hooks

Run a one-off container before a service is updated, for example database migrations:

```yaml
services:
  api:
    image: myorg/api:1.5
    x-pre_deploy:
      command: ["./migrate", "up"]
      environment:
        LOG_LEVEL: info
      timeout: 2m30s
```

## Choosing the cluster

A Compose file can name the context it belongs to, so it can't be deployed to the wrong cluster by mistake:

```yaml
x-context: prod
services: ...
```

Otherwise, `deploy` uses the current context (`unpack ctx use NAME`) or `-c NAME`.

## Managing running services

| Command | Use |
|---|---|
| `unpack ls`, `unpack ps` | List services, list containers with their machines |
| `unpack inspect SERVICE` | Details of a service |
| `unpack logs SERVICE` | Logs from all its containers (`-f` to follow) |
| `unpack exec SERVICE [CMD]` | Run a command in one of its containers |
| `unpack scale SERVICE N` | Change the number of replicas |
| `unpack stop`, `unpack start`, `unpack rm` | Stop, start or remove services |
| `unpack proxy SERVICE PORT` | Forward a service port to your laptop |
