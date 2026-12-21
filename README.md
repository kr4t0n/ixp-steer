# ixp-steer

A small daemon that steers an HAProxy front between two or more upstream nodes reached over Tailscale. It answers HAProxy's `agent-check` for every node:

- **`drain`** for a node that has been off its fast Tailscale endpoint, or slow or lossy on an ICMP probe, for longer than a debounce, or that has used its soft monthly bandwidth cap, but only while another node can take its traffic;
- **`ready N%`** for every other node, where `N` splits new connections in proportion to the bandwidth each node has left before its soft cap.

It is one static Go binary with no dependencies outside the standard library. It reads tailscaled's LocalAPI (GET only) and HAProxy's Prometheus endpoint, sends ICMP echo from an unprivileged socket, keeps monthly usage in a state file, and writes gauges for node_exporter's textfile collector. It listens only on loopback.

## How it decides

Every `intervals.decide` the daemon judges each node on three inputs:

| Input | Source | Bad when |
|---|---|---|
| Fast endpoint | `GET /localapi/v0/status` on tailscaled's socket, every `intervals.status` | the peer with the node's `address` uses no `CurAddr` matching one of its `fast_endpoints` (relayed through DERP, on another address, or missing) |
| Probe | ICMP echo to the node's `address` every `probe.interval` | over the last `probe.window`, with at least `probe.min_samples` finished, the loss ratio is above `probe.max_loss_ratio` or the nearest-rank p95 RTT is above `probe.max_p95_rtt` |
| HAProxy state and bytes | HAProxy's Prometheus exporter, every `intervals.metrics` | (used by the guards and the usage ledger below) |

A read that fails or is older than two intervals plus `intervals.request_timeout` makes its input unknown. Unknown never drains a node and never holds one back from recovery.

- **Debounce.** A node turns unhealthy after `steer.off_fast_debounce` continuously off its fast endpoint, or `steer.degraded_debounce` continuously over a probe limit.
- **Hysteresis.** An unhealthy node turns healthy again only after `steer.recovery_hold` continuously with neither input bad. One bad reading restarts the hold.
- **Soft cap.** A node whose usage this billing period has reached `billing.soft_cap_ratio` of its `monthly_cap_bytes` wants a drain.
- **Override.** The override file can force a node to drain or to stay ready (see [Override file](#override-file)).

A drain is granted in order (override, then health, then soft cap, then node order) and only when **another node that stays ready is UP in HAProxy on every backend in `haproxy.backends`**. For a health or soft-cap drain that node must also be healthy, and for a soft-cap drain it must still be under its own soft cap. So the daemon never drains every node, releases a drain at the first decide tick after a scrape shows the only peer down, and never moves traffic for cost onto a node that is down, degraded or itself out of budget.

HAProxy applies a reply only at the server's next agent check, so a scrape can still show a node `UP` and draining after its reply turned `ready`. A node counts as that peer only in a scrape that started more than `haproxy.agent_inter` after its own drain last ended (start-up counts as an end, since HAProxy may keep a drain from an earlier run). Without this, one node's drain ending and another's starting in the same tick would leave both drained until the next check.

This guard exists because of two HAProxy behaviours (checked in HAProxy 3.0's `src/check.c`, `src/tcpcheck.c` and `include/haproxy/backend.h`):

1. A failed or silent agent changes nothing, so a state the agent set stays after the agent dies.
2. A server in `DRAIN` takes no new connections even when every other server is `DOWN`, so the backend refuses every new connection.

To cover the first, the daemon also:

- **Fails open at start.** Until the longer of the two debounces has passed, every node gets `ready 100%` unless the override says otherwise.
- **Releases on stop.** On `SIGTERM` or `SIGINT` every reply turns to `ready 100%` for `steer.stop_hold`, which must be longer than `haproxy.agent_inter`, before the listener closes. Give the unit a `TimeoutStopSec` above it.
- **Exports a heartbeat.** `ixp_steer_last_update_timestamp_seconds` lets an alert fire when the daemon stops writing. `systemctl reload haproxy` resets every server's agent-set state if the daemon cannot be brought back.

### Weights

With `soft_i = soft_cap_ratio × monthly_cap_bytes_i`, each node's share is `max(soft_i − used_i, 0)`. The largest share gets `100%` and the others their ratio to it, never below `steer.min_weight_percent` (an agent `0%` would act as a drain). With nothing used yet this is the ratio of the caps; a node that ran ahead of its share gets less until the others catch up. Once every node is past its soft cap the shares use the bytes left before the caps, and past every cap the caps themselves.

### Usage

Usage is `haproxy_server_bytes_in_total + haproxy_server_bytes_out_total`, summed over every backend that has a server with the node's name. Each scrape adds the growth since the previous scrape of the same HAProxy process. A new `haproxy_process_start_time_seconds` (a reload or restart zeroes every counter) or a counter that went down counts the counter's whole value as new traffic.

The ledger and the last counters are saved together to the state file every `intervals.state_flush` and on stop, so after a daemon restart the first scrape adds exactly the traffic that passed while it was down, as long as HAProxy did not reload meanwhile. Each node's billing period starts at midnight on `reset_day` in `timezone`; a scrape in a new period starts that node at zero.

Limits of this count:

- It counts what passes through HAProxy, not what the provider bills (tunnel overhead and other traffic are left out).
- The first run with no state file only takes a baseline, so the first period misses the traffic before it.
- Traffic between the last save and an HAProxy reload that happens while the daemon is down is lost, and so is traffic an old worker still carries after a reload.

## Agent replies

One listener (`listen`) serves every backend. Give each server line `agent-send "<node name>\n"`; only the first word (split on spaces, tabs and commas, as HAProxy splits replies) is read, so `agent-send "<node name> <backend>\n"` works too.

| Reply | When |
|---|---|
| `drain` | the node drains |
| `ready N%` | the node is ready, at `N`% of the server's configured weight |
| `ready 100%` | start-up grace, the stop hold, an unknown name, or no decision yet |

Every reply is one line ended by `\n`; HAProxy ignores a reply without a line end. The daemon never sends `up`, `down` or `maint`, so the operational state stays with HAProxy's own health checks.

An HAProxy server line using it, with documentation values:

```haproxy
backend web
    balance leastconn
    default-server weight 100 check inter 5s agent-check agent-addr 127.0.0.1 agent-port 9109 agent-inter 2s
    server node-a 192.0.2.1:443 agent-send "node-a\n"
    server node-b 192.0.2.2:443 agent-send "node-b\n"
```

Expose HAProxy's metrics on loopback, for example a `frontend` with `bind 127.0.0.1:8405` and `http-request use-service prometheus-exporter if { path /metrics }`. `?scope=global&scope=server` keeps the scrape small.

## Configuration

`ixp-steer --config /etc/ixp-steer/config.json` (the default path). `ixp-steer --check-config --config <file>` validates a file and exits `0` (prints `<file>: valid, N nodes`) or `1` (prints every problem). Unknown keys are errors. Durations are Go duration strings such as `"10s"` or `"3m"`.

[`examples/config.json`](examples/config.json) is a complete file with documentation addresses and made-up names and caps. A deployment's real values belong in its own configuration management, not in this repository.

Required keys: `haproxy.backends`, and for each of at least two `nodes`: `name`, `address`, `fast_endpoints`, `monthly_cap_bytes`. Every other key has a default.

| Key | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:9109` | Agent-check listener; must be a loopback address |
| `haproxy.metrics_url` | `http://127.0.0.1:8405/metrics` | HAProxy's Prometheus endpoint; needs the `global` and `server` scopes |
| `haproxy.backends` | required | Backends a node must be `UP` on to take another node's traffic |
| `haproxy.agent_inter` | `3s` | The longest time from a reply change to HAProxy applying it: HAProxy's `agent-inter`, raised by `spread-checks` percent if set, plus a margin for the check itself (HAProxy schedules the next check when one ends). `steer.stop_hold` must be longer |
| `tailscale.socket` | `/var/run/tailscale/tailscaled.sock` | tailscaled's LocalAPI socket |
| `paths.state` | `/var/lib/ixp-steer/usage.json` | Usage state file |
| `paths.override` | `/run/ixp-steer/override` | Override file; missing means no override |
| `paths.textfile` | `/var/lib/ixp-steer/metrics/ixp_steer.prom` | Gauges for the textfile collector; must end in `.prom` |
| `intervals.status` | `2s` | LocalAPI status reads |
| `intervals.metrics` | `5s` | HAProxy scrapes |
| `intervals.decide` | `1s` | Decisions and agent reply updates |
| `intervals.textfile` | `5s` | Gauge writes |
| `intervals.state_flush` | `60s` | State file saves |
| `intervals.request_timeout` | `2s` | Timeout of each LocalAPI and HAProxy request |
| `probe.interval` | `1s` | One echo request per node per interval |
| `probe.timeout` | `2s` | A request with no reply by then is lost; shorter than `probe.window` |
| `probe.window` | `30s` | Rolling window for loss and p95 |
| `probe.min_samples` | `10` | Fewer finished samples make the probe unknown |
| `probe.max_loss_ratio` | `0.03` | Loss above this is bad, in `(0, 1)` |
| `probe.max_p95_rtt` | `100ms` | p95 RTT above this is bad |
| `steer.off_fast_debounce` | `10s` | Continuously off the fast endpoint before a node is unhealthy |
| `steer.degraded_debounce` | `30s` | Continuously over a probe limit before a node is unhealthy |
| `steer.recovery_hold` | `3m` | Continuously clean before an unhealthy node is healthy again |
| `steer.stop_hold` | `5s` | `ready 100%` to every server after a stop signal |
| `steer.min_weight_percent` | `10` | Lowest weight sent to a ready node, in `[1, 100]` |
| `billing.soft_cap_ratio` | `0.9` | Share of a node's cap at which it wants a drain, in `(0, 1]` |
| `billing.reset_day` | `1` | Day of the month a billing period starts, `1`–`28` |
| `billing.timezone` | `UTC` | IANA time zone of the period start (the zone database is built in) |
| `nodes[].name` | required | HAProxy server name and the agent-send word; letters, digits, `.`, `_`, `-` |
| `nodes[].address` | required | The node's IPv4 tailnet address: the probe target and the LocalAPI peer |
| `nodes[].fast_endpoints` | required | `IP:port` or `IP:*` (`[IPv6]:port` for IPv6) that count as the fast path |
| `nodes[].monthly_cap_bytes` | required | Monthly cap in bytes, in + out |
| `nodes[].reset_day` | `billing.reset_day` | This node's period start day |
| `nodes[].timezone` | `billing.timezone` | This node's period time zone |

With the default probe settings one lost echo in a full window is a 3.3% loss and already over `0.03`, so two losses within about `probe.window` keep the probe bad for longer than `steer.degraded_debounce`. Raise `probe.window` or `probe.max_loss_ratio` if the path's normal loss drains nodes.

## Override file

One directive per line, `drain <node>` or `ready <node>`; blank lines and lines starting with `#` are skipped. Any bad line (unknown action or node, a node twice) makes the daemon ignore the whole file and set `ixp_steer_override_error 1`. Removing the file returns every node to automatic control.

- `drain <node>` drains the node when another node is `UP` in HAProxy and not draining, even if that node is unhealthy, and even during the start-up grace.
- `ready <node>` keeps the node ready whatever its health or usage.

## Gauges

Written atomically to `paths.textfile` every `intervals.textfile`. Per-node gauges carry a `node` label.

| Gauge | Meaning |
|---|---|
| `ixp_steer_build_info{version}` | Always `1` |
| `ixp_steer_last_update_timestamp_seconds` | When the file was written; alert when it goes stale |
| `ixp_steer_last_decision_timestamp_seconds` | When every node was last decided |
| `ixp_steer_starting` / `ixp_steer_stopping` | `1` during the start-up grace / the stop hold |
| `ixp_steer_tailscale_status_ok` / `ixp_steer_haproxy_scrape_ok` | `1` when a recent read succeeded |
| `ixp_steer_probe_running` | `1` when the ICMP socket is open |
| `ixp_steer_override_error` | `1` when the override file is ignored |
| `ixp_steer_state_save_ok` | `1` when the last state save succeeded |
| `ixp_steer_soft_cap_ratio` | `billing.soft_cap_ratio` |
| `ixp_steer_agent_unknown_requests` | Agent requests naming no configured node since start |
| `ixp_steer_node_drain` | `1` while the reply is `drain` |
| `ixp_steer_node_weight_percent` | Weight sent while ready |
| `ixp_steer_node_healthy` | Debounced health |
| `ixp_steer_node_drain_wanted{reason}` | `1` for the reason a drain is wanted: `override`, `health` or `quota` |
| `ixp_steer_node_drain_blocked` | `1` when a wanted drain was refused by the guard |
| `ixp_steer_node_fast_endpoint` / `ixp_steer_node_probe_ok` | `1` good, `0` bad, `-1` unknown |
| `ixp_steer_node_probe_samples`, `_probe_loss_ratio`, `_probe_rtt_p95_seconds` | The probe window |
| `ixp_steer_node_haproxy_up` | `1` when `UP` on every configured backend |
| `ixp_steer_node_override` | `0` none, `1` ready, `2` drain |
| `ixp_steer_node_usage_bytes` / `_cap_bytes` | Usage this period / the monthly cap |
| `ixp_steer_node_period_start_timestamp_seconds` | Start of the billing period |
| `ixp_steer_node_agent_last_request_timestamp_seconds` | When HAProxy last asked about the node |

## Running it

The daemon needs no root and no capability:

- **ICMP.** The process's group must be inside `net.ipv4.ping_group_range`. Otherwise the probe stays off (`ixp_steer_probe_running 0`) and its input stays unknown.
- **LocalAPI.** Any local user may read tailscaled's status.
- **Files.** It writes only the state file and the gauges file, each through a temporary file in the same directory, and creates those two directories if they are missing. It only reads the override file.

A systemd unit along these lines fits it:

```ini
[Service]
ExecStart=/usr/local/bin/ixp-steer --config /etc/ixp-steer/config.json
User=ixp-steer
StateDirectory=ixp-steer
RuntimeDirectory=ixp-steer
RuntimeDirectoryPreserve=yes
Restart=always
RestartSec=2
TimeoutStopSec=15
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
```

Validate a config before installing it with `ixp-steer --check-config --config <file>`. Point node_exporter's `--collector.textfile.directory` at the directory of `paths.textfile`.

## Development

Prerequisites: the Go version in `go.mod`, [pre-commit](https://pre-commit.com) and [gitleaks](https://github.com/gitleaks/gitleaks) on `PATH`. Once per clone:

```sh
pre-commit install
```

| Task | Command |
|---|---|
| Test | `go test -race ./...` |
| Lint | `gofmt -l .`, `go vet ./...`, `go tool staticcheck ./...`, `shellcheck scripts/*.sh` |
| Vulnerabilities | `go tool govulncheck ./...` |
| Release build | `scripts/build.sh <version> <output-file>` |

`scripts/build.sh` refuses a Go other than the one `go.mod` pins, and builds with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 -trimpath -ldflags "-w -X main.version=<version>"`. The binary keeps its symbol table and Go's VCS stamp, so `go version -m ixp-steer-linux-amd64` prints the commit it was built from and whether the tree was modified. The same commit, Go and version string give the same bytes, which CI checks on every run by rebuilding from a `git clone` elsewhere. `scripts/check-build.sh <binary> <commit>` fails unless the binary is static, stamped with that commit and `vcs.modified=false`, and has a `.symtab` section; CI runs it on both builds.

## Releases

Pushing a tag `vMAJOR.MINOR.PATCH` that points at a commit on `main` runs `.github/workflows/release.yml`. It tests, builds with `scripts/build.sh <tag>`, checks with `scripts/check-build.sh` that the binary is stamped with the tag's commit from a clean tree, and creates a GitHub Release with two assets:

- `ixp-steer-linux-amd64`, the static binary;
- `checksums.txt`, its `sha256sum` line.

`gh release create` makes the release a draft, uploads both assets, and only then publishes it, as GitHub recommends for [immutable releases](https://docs.github.com/en/code-security/supply-chain-security/understanding-your-software-supply-chain/immutable-releases).

Nothing publishes on a pull request or a push to `main`. A published tag or asset is never moved or replaced; a fix is a new tag. To check a release, download both assets and run `sha256sum --check checksums.txt`, read `go version -m` for its commit, or rebuild the tag from a clean clone with the same Go and compare.
