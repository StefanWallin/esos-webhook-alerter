# esos-webhook-alerter

The **alerter** half of the uptime monitor pair (the data-recorder half is
[uptime-monitor-esos](https://github.com/StefanWallin/uptime-monitor-esos)).
This component consumes the recorded uptime history — an OpenSearch /
Elasticsearch index or a JSONL file — and drives Discord notifications:

- `❌ [Group] label: DOWN — detail [source]` — only after the blip
  suppression window (default 5 min outages never alert)
- `✅ [Group] label: recovered (was down 2 days 3h 45m) [source]` — only for
  outages that were long enough to alert
- `❌ [Group] label: still DOWN (total …) [source]` — reminder after the
  cooldown (default 15 min)
- daily stoplight digest: 🟢 ≥ 99 %, 🟡 ≥ 95 %, 🔴 below, ⚪ no data

It runs **no probes** and is restart-safe: outages, durations and reminder
timing are derived from the recorded history (so restarting the alerter never
resets or re-spams an ongoing incident).

## Configuration: shared topology + alerter policy

The alerter consumes **the same shared probes file** as the recorder
(groups, addresses, probe types, ids, labels), so check ids and labels
always agree, plus its own alerter config:

| file | consumed by | contents |
|---|---|---|
| `probes.yaml` (shared) | recorder + alerter | groups, probe types, ids, labels; optional per-group/probe `levels` and digest `window` overrides |
| alerter config | alerter only | vantage tag, poll cadence, alert windows, digest defaults, webhook wiring |

Full examples: [`examples/`](examples/) (cluster + standalone host) —
the alerter-specific slice:

```yaml
monitor:
  source: cluster            # vantage tag on alerts and digest
  poll_seconds: 60           # how often history is evaluated
  probes_file: probes.yaml   # shared probe topology (see recorder repo)
  state_dir: /state          # alert bookkeeping (outage start / last notified)
  es:                        # history source: OpenSearch ...
    url: https://opensearch.internal:9200
    index: uptime-monitor
    insecure: true
  # history_file: /path/history.jsonl   # ... or JSONL (no OpenSearch)
  webhook:
    secret_name: uptime-monitor-secrets   # k8s Secret holding the webhook URL
    secret_key: discord-webhook           # key inside that secret
    path: /run/upm/discord-webhook        # mount path the alerter reads
alerts:
  grace_period: 5m           # outages shorter than this never alert
  reminder_every: 15m        # "still DOWN" reminder cadence
digest:
  timezone: Europe/Stockholm
  window: 24h                # default digest window
  no_data_emoji: "\u26AA"
  levels:                    # global baseline (probe > group > global)
    - at_least_pct: 99
      emoji: "\U0001F7E2"     # green
    - at_least_pct: 95
      emoji: "\U0001F7E1"     # yellow
    - emoji: "\U0001F534"     # red (fallback)


## Credentials & secrets

**OpenSearch mode requires secrets.** When `monitor.es` is configured, both
environment variables must be present:

| variable | required | meaning |
|---|---|---|
| `UPM_ES_USER` | when `monitor.es` is set | OpenSearch/Elasticsearch user |
| `UPM_ES_PASSWORD` | when `monitor.es` is set | OpenSearch/Elasticsearch password |
| `UPM_WEBHOOK_FILE` | fallback | webhook URL file when `monitor.webhook.path` is not set |

The Discord webhook URL itself must live in a **secret** (Kubernetes Secret
or a root-only file). The config file only declares the secret's name, key
and mount path — never the value.

## Modes

```
esos-webhook-alerter [--config FILE] [run|cycle|digest|validate]
```

| mode | behaviour |
|---|---|
| `run` (default) | evaluate history forever, every `poll_seconds` |
| `cycle` | exactly one evaluation, then exit (systemd timers) |
| `digest` | post the daily stoplight message and exit |
| `validate` | parse the config, print the alertable checks, exit |

## How the alerting works

Every poll reads, per check: the latest recorded status and the outage start
(derive from the first DOWN document after the last OK). Alerts fire when an
outage crosses the suppression window; recovery messages use the measured
duration; reminders follow the cooldown. Because state derives from history,
the alerter is restart-safe and stateless by design.

## Container image

```
ghcr.io/stefanwallin/esos-webhook-alerter
```

Tags: `latest` (main), semver on tags. Multi-arch (amd64 + arm64). A `ghcr.io`
login is required while the package is private.

## Kubernetes

See [`examples/kubernetes/`](examples/kubernetes/): Deployment (run mode),
digest CronJob (07:00 `timeZone: Europe/Stockholm`), ConfigMap and secret
wiring.

## Development

```
go test ./... -race
golangci-lint run
CGO_ENABLED=0 go build -o esos-webhook-alerter .
```

Lint and tests run in CI on every push and pull request.

## License

[MIT](LICENSE)
