# Certificates and TLS

Caddy runs on every machine and gets a certificate for each hostname a service publishes with `/https` (see
[Deploying apps](deploying-apps.md#ingress)). Certificates and ACME accounts are kept in the cluster store, their
private keys sealed with the [cluster key](secrets.md#the-cluster-key), so one machine obtains a certificate and the
others use it.

## See the certificates

```sh
unpack caddy cert status        # what each machine serves for each hostname, and the last error
unpack caddy cert ls            # the certificates in cluster storage
```

`unpack caddy cert status` asks every machine (`-m` picks some) for:

- **the hostnames its Caddy serves over HTTPS**, from the config Caddy runs, including `x-caddy` sites;
- **the certificate it serves** for each: the machine makes a TLS handshake with its own Caddy and reports the
  issuer, expiry and SHA-256. `no` means Caddy has no certificate for it yet;
- **its last attempt** to obtain or renew one, from its Caddy container's logs since the container started: when,
  whether it succeeded, the error, and when Caddy retries.

```
HOSTNAME          MACHINE  SERVING       ISSUER                 EXPIRES                 LAST ATTEMPT
app.example.com   node-1   3f2a9c1d0b7e  Let's Encrypt (R11)    2027-03-14 (3 months)   obtain succeeded 2 hours ago
app.example.com   node-2   3f2a9c1d0b7e  Let's Encrypt (R11)    2027-03-14 (3 months)   -
new.example.com   node-1   no            -                      -                       obtain failed 1 minute ago, retrying in 2 minutes: ...connection refused
```

A machine with no attempt loaded the certificate from cluster storage, which is normal: only the machine that wins
the lock obtains it. Attempts are lost when the Caddy container is recreated, not when `unpackd` restarts. `-o json`
gives the same as JSON.

Common errors:

| Error mentions | Usually means |
|---|---|
| `connection refused`, `timeout during connect` | The hostname's DNS doesn't point at a machine running Caddy, or port 80 isn't open to the internet |
| `NXDOMAIN`, `no valid A records` | The hostname has no DNS record |
| `rateLimited` | The CA's rate limit; use `letsencrypt-staging` while testing |
| `CAA record` | A CAA record forbids the CA |

## TLS settings

```sh
unpack caddy tls show
unpack caddy tls set --email ops@example.com
unpack caddy tls set --ca letsencrypt-staging
unpack caddy tls set --ca https://ca.internal:14000/dir --ca-root root.pem
unpack caddy tls set --clear
```

| Setting | Values |
|---|---|
| `--email` | The ACME account's email: the CA sends expiry warnings to it. Required for ZeroSSL |
| `--ca` | `letsencrypt`, `letsencrypt-staging`, `zerossl`, the `https` URL of an ACME directory, or empty for Caddy's default: Let's Encrypt, with ZeroSSL as a fallback |
| `--ca-root` | A file with PEM root certificates to trust for a directory URL, for a private or test CA. `-` reads stdin |

Flags left out keep their value. A new `--ca` without `--ca-root` drops the root, since it belonged to the old
directory.

- The settings are stored in the cluster and go into the global options of every machine's Caddyfile within
  seconds (`unpack caddy config` shows them).
- **The caddy service's own Caddy config wins.** If its global options set `email`, `acme_ca`, `acme_ca_root`,
  `acme_eab`, `cert_issuer` or `local_certs`, the settings aren't applied, and `unpack caddy tls show` says so.
- A new CA is used for certificates obtained from then on. Caddy keeps serving the certificates it has until they're
  due for renewal; certificates from different CAs are stored apart.

## The DNS challenge and wildcard hostnames

By default the CA checks a hostname by fetching a file from it over port 80. With the DNS challenge, Caddy creates a
TXT record with your DNS provider instead. It's the only way to get a wildcard certificate, and it works for
hostnames the CA can't reach, such as internal ones.

**1. Run a Caddy with the provider.** The default image, `ghcr.io/unlabs-dev/caddy-uncloud`, includes only
Cloudflare. For another provider, build one from the [unpack-apps](https://github.com/svnix-solutions/unpack-apps/tree/main/caddy) recipe with the
providers you need, then deploy it:

```sh
docker build --build-arg DNS_PROVIDERS=cloudflare -t caddy-dns:1 \
  https://github.com/svnix-solutions/unpack-apps.git#main:caddy
unpack image push caddy-dns:1
unpack caddy deploy --image caddy-dns:1
```

`unpack caddy tls show` lists the DNS providers of the running Caddy.

**2. Store the credentials as secrets** (see [Secrets](secrets.md)), and **3. set the provider:**

```sh
printf %s "$CF_API_TOKEN" | unpack secret set dns/cloudflare
unpack caddy tls dns set cloudflare --secret api_token=dns/cloudflare
unpack caddy tls dns clear
```

| Provider | Secrets (`--secret PARAM=SECRET`) | Options (`--option PARAM=VALUE`) |
|---|---|---|
| `cloudflare` | `api_token`; optional `zone_token` | |
| `route53` | `access_key_id`, `secret_access_key`; optional `session_token` | optional `region` |
| `digitalocean` | `api_token` | |
| `hetzner` | `api_token` | |
| `rfc2136` | `key` (the TSIG secret, base64) | `server` (host:port), `key_name`, `key_alg` (such as `hmac-sha256`) |

- The DNS challenge is used for wildcard hostnames only, unless `--all-hostnames` is set: then for every hostname.
- For a zone that public DNS doesn't serve, `--resolver HOST[:PORT]` (up to 4) names the DNS servers Caddy asks to
  find the zone and to see the record appear. They apply to the sites Unpack generates, not to `x-caddy` ones.
- The setting is refused if a secret isn't stored, or the running Caddy lacks the provider.
- Each machine writes the secrets to files in its Caddy config directory that only root can read
  (`/var/lib/unpack/caddy/dns`). Caddy reads them with `{file.*}` placeholders, so the values are neither in the
  Caddyfile nor in Caddy's config API. A changed secret reaches Caddy within seconds.
- A caddy service config that sets its own issuer options (including `acme_dns`) wins here too: wildcard sites
  then use that config.

**Wildcards.** Publish `*.example.com` like any hostname, for example `x-ports: ["*.example.com:8080/https"]`.
It serves every hostname one label below `example.com` that no other service publishes, with one certificate.

## Uploaded certificates

To serve a certificate you obtained elsewhere, upload it with its key:

```sh
unpack caddy cert add shop --cert fullchain.pem --key privkey.pem
unpack caddy cert uploaded      # name, hostnames, issuer, expiry
unpack caddy cert rm shop
```

- The chain must start with the certificate, followed by any intermediates, and the key must match it. Encrypted
  keys aren't accepted. Uploading again under the same name replaces it.
- The key is sealed with the [cluster key](secrets.md#the-cluster-key), so uploading waits until every machine holds
  it, as for secrets.
- Caddy serves an uploaded certificate for every published hostname it covers, wildcards included, instead of one
  from the CA. Of several, one naming the hostname exactly beats a wildcard, then the one valid longest.
- **Expired uploaded certificates are dropped**, and Caddy goes back to the CA for their hostnames.
  `unpack caddy cert status` says which hostnames an uploaded certificate serves.

## Expiry alerts

The `certificate_expiry` [alert rule](alerts.md) fires when a certificate for a published hostname expires within
14 days (warning) or 3 days (critical): an uploaded one that needs replacing, or one from the CA that Caddy keeps
failing to renew. For certificates valid less than 90 days, the days scale down with the lifetime, since CAs renew
them later. Change the days with `unpack alert rules set certificate_expiry warning=21 critical=7`.

## The cluster domain

Services without a hostname get `<service>.<cluster domain>`. `unpack dns show` prints it and `unpack dns set`
changes it; see [Deploying apps](deploying-apps.md#ingress).
