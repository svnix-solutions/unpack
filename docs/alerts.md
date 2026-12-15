# Alerts

Unpack's machines watch the cluster and send notifications when something goes wrong. They check the rules
themselves, so alerts keep coming with no client connected.

- **Each machine** checks the rules about itself every 15 seconds, right after it samples its metrics: its CPU,
  memory and disks, its containers, and its scheduled snapshots.
- **The up machine with the lowest ID** also checks the cluster-wide rules: machines that are down and services that
  are degraded. A down machine can't report itself, so another machine does. If that machine goes down, the next one
  takes over.

An alert sends **one notification when it starts and one when it ends**. It isn't repeated while it lasts. Events,
such as a failed scheduled snapshot, have nothing to end, so they send one notification.

## Rules

Every rule is on by default.

| Rule | Fires when | Default | Severity |
|---|---|---|---|
| `machine_down` | The other machines see a machine down | for 2 minutes | critical |
| `cpu` | A machine's CPU use is over a limit | 90% for 10 minutes | warning |
| `memory` | A machine's memory use is over a limit | 90% for 5 minutes | warning |
| `disk` | A filesystem is fuller than a limit | 85% warning, 95% critical | warning, then critical |
| `restart_loop` | A container restarts several times in a window | 3 times in 10 minutes | warning |
| `container_down` | A container isn't running, or its health check fails | for 5 minutes | warning |
| `service_degraded` | Fewer of a service's containers are running than it has | for 5 minutes | warning; critical when none run |
| `snapshot_failed` | A scheduled snapshot fails, or is skipped twice in a row | | critical |
| `deploy_failed` | A client reports a failed deploy | | warning |
| `build_failed` | A client reports a failed build | | warning |
| `certificate_expiry` | A certificate Caddy serves for a published hostname expires soon: renewal keeps failing, or an uploaded one needs replacing | 14 days warning, 3 days critical; scaled down for certificates valid under 90 days | warning, then critical |

Some details:
- **Memory use** is total memory minus available memory, so the page cache doesn't count.
- **Disk use** is counted like `df`: used space as a share of used plus available space. The filesystems are `/`,
  Docker's data root and unpackd's data directory.
- **A disk alert that gets worse** sends one more notification, "now critical", to every channel that takes critical
  alerts.
- **Restarts** are counted from what this machine has seen since it started, so a restart of unpackd starts the
  window again.
- **Containers that are stopped on purpose** still count as down. Turn `container_down` off for a service whose
  containers are meant to exit, such as a batch job.
- **The `deploy_failed` and `build_failed` events** come from a client, through the `RaiseAlert` call.

See and change the rules:

```sh
unpack alert rules
unpack alert rules set cpu percent=95 for=15m
unpack alert rules set restart_loop off
unpack alert rules cluster-name prod   # shown in every notification
```

### Overrides

A machine can have its own `cpu`, `memory` and `disk` rules. A service can have its own `restart_loop`,
`container_down` and `service_degraded` rules, or turn them off. A rule without an override uses the cluster's.

```sh
unpack alert override machine db-1 disk warning=90 critical=97
unpack alert override service batch container_down off
unpack alert override service batch container_down clear   # back to the cluster's rule
unpack alert override ls
```

## Channels

A channel is where notifications go. Without one, alerts are recorded but not sent anywhere. Adding a channel sends
a test notification first, from the machine you're connected to, and saves it only if that works. Use
`--critical-only` for a channel that should get only critical alerts.

```sh
unpack alert channel add-slack ops --url https://hooks.slack.com/services/...
unpack alert channel add-webhook pager --url https://example.com/hooks/unpack --secret "$SECRET" --critical-only
unpack alert channel add-email oncall --host smtp.example.com --user unpack --password "$PASSWORD" \
  --from unpack@example.com --to oncall@example.com
unpack alert channel add-discord dev --url https://discord.com/api/webhooks/...
unpack alert channel add-teams ops-teams --url https://....logic.azure.com/workflows/...
unpack alert channel add-telegram phone --token "$BOT_TOKEN" --chat -1001234567890 --critical-only
unpack alert channel ls
unpack alert channel test ops
unpack alert channel rm ops
```

### Webhook

A webhook gets a JSON body by POST:

```json
{
  "event": "firing",
  "cluster": "prod",
  "text": "[prod] Warning: Disk / on node-1 is 91% full (limit 85%)",
  "alert": {
    "id": "disk:1f0c...:/",
    "rule": "disk",
    "severity": "warning",
    "state": "firing",
    "summary": "Disk / on node-1 is 91% full (limit 85%)",
    "machine": "node-1",
    "filesystem": "/",
    "started": "2026-12-13T10:00:00Z"
  }
}
```

`event` is `firing`, `escalated`, `resolved` or `test`. The `X-Unpack-Event` header has it too. With a secret, the
`X-Unpack-Signature` header is `sha256=` and the hex HMAC-SHA256 of the body, made with the secret. Check it before
trusting the body.

### Slack

Slack gets a message through an incoming webhook: the headline in bold, and the alert's details below it.

### Email

Email goes through an SMTP server as plain text, with the headline as the subject. `--security` is `starttls` (the
default, on port 587), `tls` (port 465) or `none`. Use `none` only for a server on the same trusted network.

### Discord

Discord gets an embed through a channel's webhook (the channel's settings › Integrations › Webhooks): the headline
as the title, its edge coloured by severity, and the alert's details as fields. Mentions are turned off, so an
alert's text can't ping anyone.

### Teams

Teams gets an Adaptive Card through a workflow (Workflows › "Post to a channel when a webhook request is received"):
the headline, coloured by severity, and the alert's details as a fact set. The old Office 365 connectors aren't
supported, since Microsoft is retiring them.

### Telegram

Telegram gets a message from a bot: make one with @BotFather and add it to the group or channel. `--chat` is the
chat's numeric ID (negative for groups) or `@channelname` for a public channel. The message is the headline in bold
and the details below it. `--api-url` points at a self-hosted Bot API server in place of `api.telegram.org`.

An error from a channel is stored on the alert without its URL or token, since the URLs of Slack, Discord and Teams
webhooks and a bot's token work as passwords.

## Delivery

The machine that owns an alert sends its notifications: the machine the alert is about, or for the cluster-wide
rules the machine that checks them. A notification that fails is retried, waiting 10 seconds at first and doubling
up to 10 minutes. After an hour it's given up and marked as failed on the alert. If the owner goes down with
notifications still to send, the machine that checks the cluster-wide rules sends them.

## Alerts

```sh
unpack alert ls            # firing first, then the rest, newest first
unpack alert ls --firing
```

Alerts are kept in the cluster store for 30 days after they end, with the result of every notification.

## Limits

- **No repeats, no muting:** an alert sends one notification when it starts and one when it ends. To silence a rule
  for a while, turn it off.
- **Channel secrets** are sealed with the cluster key in the cluster store, so every machine can send and nothing
  else can read them (see [Secrets](secrets.md#credentials-the-cluster-already-keeps)). `unpack alert channel ls`
  doesn't show them; changing a channel without its secret keeps the stored one.
- **Duplicates are rare but possible:** while two machines disagree for a moment about which one is up, both may send
  a cluster-wide alert.
- **These six channel types only.** Anything else that takes a webhook can use the JSON webhook.
