# Secrets

Unpack stores named secrets in the cluster and gives them to containers as files or environment variables. They're
sealed with the **cluster key**, which only the machines hold, and no command or API returns their values. The
machine that starts a container reads the secrets it uses, so containers start again after a reboot, a restart or a
reschedule without a client.

## Store a secret

```sh
printf %s "$DB_PASSWORD" | unpack secret set shop/db_password
unpack secret set tls/key -f key.pem
unpack secret ls
unpack secret rm shop/db_password
```

- A name is 1 to 128 letters, digits, `.`, `_`, `-` and `/`, starting with a letter or digit. Use `/` to group
  them, for example `shop/prod/db_password`.
- A value is at most 64 KiB, stored exactly as given: `echo` adds a newline, `printf %s` doesn't.
- `unpack secret ls` shows each secret's size, when it changed and which services use it, never its value.
- `rm` refuses a secret that a service uses. With `--force`, running containers keep their value, but new ones
  fail to start until it's stored again.

## Use it in a Compose file

Declare it as an external secret. `name` is the stored name, when it differs from the key:

```yaml
services:
  web:
    image: myorg/web
    secrets:
      - db_password                     # the file /run/secrets/db_password
      - source: tls_key
        target: /etc/web/key.pem
        uid: "101"
        mode: 0400
    environment:
      API_TOKEN: secret://api_token     # an environment variable

secrets:
  db_password:
    external: true
    name: shop/db_password
  tls_key:
    external: true
    name: tls/key
  api_token:
    external: true
```

- **Files** are written into the container when it's created, owned by root with mode 0400 unless `uid`, `gid` or
  `mode` say otherwise. A relative `target` goes under `/run/secrets`. Prefer files: environment variables show up in
  `docker inspect` on the machine and are inherited by every process in the container.
- **Environment variables** use `secret://NAME`. A value with a NUL byte can only be a file.
- A pre-deploy hook inherits the service's environment, including its secrets, but can't set its own from a cluster
  secret.
- Secrets from your shell, a file or a command (`environment`, `file`, `x-command`) still work as before for
  environment variables: the CLI resolves them when you deploy. Only cluster secrets can be files.

A deploy fails if a secret it needs isn't stored.

## Changing a secret

`unpack secret set` with a new value doesn't restart anything. The services that use it are shown as **needs
redeploy** in `unpack secret ls`, and the next `unpack deploy` recreates their containers, even if nothing else
changed: each container records the revision of each secret it was deployed with.

## The cluster key

- The first machine of a cluster creates a random 256-bit key and keeps it in `/var/lib/unpack/cluster.key`
  (mode 0600). It's never written to the cluster store.
- A machine that joins asks another machine for it over the machine API, inside WireGuard. Each machine records in
  the cluster store the ID of the key it holds.
- Values are sealed with AES-256-GCM and bound to the record that holds them.
- **Secrets can only be stored once every machine holds the key**, so every machine can start the containers that
  need them. `unpack secret ls` lists the machines it's waiting for.
- If every machine loses the key, the sealed values can't be opened: store the secrets again. A copy of the cluster
  store, or of a backup of it, reveals nothing without the key.

## Credentials the cluster already keeps

The same key seals the credentials other features store in the cluster store:

- snapshot targets' storage credentials;
- alert channels' secrets: webhook secrets, Slack, Discord and Teams URLs, Telegram bot tokens and email passwords;
- Caddy's private keys: certificate keys and ACME account keys.

After an upgrade, they're sealed once every machine runs a version with the cluster key and holds it: until then,
older machines still need to read them. The up machine with the lowest ID rewrites them. `unpack alert channel ls`
no longer shows channel secrets; changing a channel without giving its secret keeps the stored one.

Configs (`configs:` in a Compose file) aren't secrets, but their contents stay off the cluster store, like services'
environment variables: the cluster store records a config's name, not its contents. The contents are kept only in
the database of each machine that runs the service, `/var/lib/unpack/machine.db`, and in its containers. A container
record written by an earlier version loses its contents when its machine next syncs its containers, which it does when
`unpackd` starts. Use a secret for anything sensitive all the same: a secret is sealed, and is given only to the
services that declare it.
