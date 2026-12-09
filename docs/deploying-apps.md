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

`unpack caddy config` shows the configuration Caddy runs with; `unpack caddy logs` shows its logs.

## Service discovery

Containers reach each other by name on the `unpack` network: `http://api.internal:8080` resolves to all
healthy `api` containers on any machine (DNS round-robin). Services don't need published ports to talk to
each other.

## Images

- **Public or private registries:** use `image:` as usual. Machines pull the image themselves.
- **Local images:** `unpack image push myapp:latest` uploads an image from your Docker to every machine (or
  `-m machine1,machine2`), sending only missing layers.
- **Builds:** services with `build:` are built with your local Docker during `unpack deploy` and pushed to the
  machines. Use `--no-build`, `--no-cache`, `--build-arg` and `--build-pull` to control it, or `unpack build`
  to build only.

`unpack images` lists images on each machine; `unpack image rm` removes them.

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

Reference secrets in environment variables as `secret://NAME`. The CLI resolves them when you deploy, so the
value never needs to be in the Compose file:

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
