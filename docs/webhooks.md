# Webhooks

A cluster can receive webhooks, such as a git host's push events, for a client the internet can't reach: a tool on
a laptop, or a service behind NAT. The cluster's machines check each delivery and keep it until the client collects
it. The client never needs a public address, and deliveries made while it's offline wait for it.

## How it works

1. A hostname is set for the cluster's webhooks, such as `hooks.example.com`. It must point at the cluster's
   machines, like a service's hostname, and gets a certificate the same way (see [Certificates and TLS](tls.md)).
2. Every machine's Caddy serves `https://<hostname>/<hook>` and passes each request to its own machine.
3. The machine checks the delivery against the cluster secret `hook/<hook>` (see [Secrets](secrets.md)). A hook
   exists while its secret does: deliveries to a hook without one get 404.
4. A delivery that checks out is kept in the cluster store, sealed with the cluster key, and the sender gets 202.
5. The client lists the kept deliveries over its usual connection to the cluster, handles them, and deletes them.

The sender signs a delivery one of two ways:

| Sender | Header | Check |
|---|---|---|
| GitHub, Gitea, Forgejo | `X-Hub-Signature-256: sha256=<hex>` | HMAC-SHA256 of the body, keyed with the secret |
| GitLab | `X-Gitlab-Token: <secret>` | Equal to the secret |

Unsigned or wrongly signed deliveries get 401, and nothing is kept.

## Limits

- A body is at most 1 MiB; a larger one gets 413.
- At most 100 deliveries are kept for one hook. Once there are that many, further deliveries get 503 until the
  client collects some, so the sender's own retries can deliver them later.
- A delivery keeps the event and delivery ID headers (`X-GitHub-Event`, `X-Gitea-Event` or `X-Gitlab-Event`, and
  `X-GitHub-Delivery`, `X-Gitea-Delivery` or `X-Gitlab-Event-UUID`) and the body. Other headers aren't kept.
- A service that serves the same hostname wins: the webhooks aren't served on it.

## Commands

```sh
# Serve the webhooks on a hostname, show it, or stop serving them. Kept deliveries stay.
unpack hook host hooks.example.com
unpack hook host
unpack hook host --unset

# Make a hook with a new random secret, stored as the cluster secret hook/shop. Prints the URL and the secret to give
# the sender; the secret isn't shown again. Running it again replaces the secret.
unpack hook add shop

# List the deliveries waiting to be collected, for every hook or one; delete handled ones.
unpack hook ls
unpack hook ls shop
unpack hook rm 0001765797600000000000-1a2b3c4d

# Remove a hook: its deliveries are refused from then on.
unpack secret rm hook/shop
```

A client uses the `Hooks` API (`api/pb/hooks.proto`): `ListHookDeliveries`, then `DeleteHookDeliveries` once it has
handled them. A delivery's ID orders deliveries by when they were received.

## Security

- The receiver listens only on the machine IP (`10.210.N.1`), on TCP 51080, for Caddy. Containers can reach it
  there too, but every delivery is still checked against its hook's secret.
- Deliveries can hold commit messages and authors' addresses, so they're sealed in the cluster store like other
  credentials, and stored only once every machine holds the cluster key.
