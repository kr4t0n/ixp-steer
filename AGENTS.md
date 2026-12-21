# AGENTS.md

How to build, test and change ixp-steer. What it does, its config and its gauges are in README.md.

## Layout

| Path | What |
|---|---|
| `cmd/ixp-steer` | Flags, `--check-config`, `--version`, signal handling |
| `internal/config` | JSON config: defaults, validation, fast-endpoint patterns |
| `internal/steer` | The decision engine (debounce, hysteresis, guards, weights) and the override file. Pure: time comes in as an argument |
| `internal/agent` | The agent-check listener and its replies |
| `internal/tailscale` | LocalAPI status client and parser |
| `internal/haproxy` | Prometheus text parser for the HAProxy series the daemon reads, and its client |
| `internal/probe` | Unprivileged ICMP pinger and the rolling loss/p95 window |
| `internal/usage` | Billing periods, the usage ledger and the atomic state file |
| `internal/textfile` | Gauge rendering for node_exporter's textfile collector |
| `internal/daemon` | Wiring: pollers, the decide loop, gauges, start and stop |
| `scripts/build.sh` | The one release build command, used by CI and the release workflow |
| `scripts/check-build.sh` | Fails unless a built binary is static, stamped with the given commit from a clean tree, and keeps `.symtab` |

The binary uses only the standard library. `go.mod`'s `require` lines exist only for the `tool` directives (staticcheck, govulncheck); `go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./cmd/ixp-steer` lists only this module's packages.

## Build, test, verify

```sh
gofmt -l .                       # prints nothing
go mod tidy -diff                # prints nothing
go vet ./...
go tool staticcheck ./...
shellcheck scripts/*.sh
go test -race ./...
go tool govulncheck ./...
out="$(mktemp -d)/ixp-steer"
scripts/build.sh dev "$out"
scripts/check-build.sh "$out" "$(git rev-parse HEAD)"   # fails on a tree with changes
```

- Every test is offline: fakes on loopback TCP, on a Unix socket in `t.TempDir()`, or an in-memory `net.PacketConn` for the pinger. `TestICMPLoopback` opens a real ICMP socket and skips where `net.ipv4.ping_group_range` leaves the user's group out; read `go test -v` output to see whether it ran.
- `internal/daemon`'s end-to-end test runs the whole daemon with intervals in milliseconds. Assertions on gauges poll, since the file is rewritten every tick.
- `scripts/build.sh` exits if the local Go differs from `go.mod`'s `go` line, because the binary would then differ from the release.
- The build keeps Go's VCS stamp and the symbol table: never add `-buildvcs=false` or `-s`. The stamp makes the bytes depend on the commit and on whether the tree is clean, so compare builds made from clean clones of one commit, never from an exported copy (`git archive` has no `.git`, so it builds unstamped).

## CI and releases

`.github/workflows/ci.yml` runs on pushes to `main` and pull requests to it. Its jobs are `lint`, `test`, `build`, `vuln` and `secret-scan`. These names are, or will become, required checks on `main`: renaming one blocks every merge until the ruleset is updated, so a change that renames one says so in its pull request.

`.github/workflows/release.yml` runs only on `v*` tag pushes. It checks the tag is `vMAJOR.MINOR.PATCH` on `main`, tests, builds `ixp-steer-linux-amd64`, checks its stamp is the tag's commit, writes `checksums.txt`, and creates the GitHub Release with `gh release create`, which drafts, uploads both assets, then publishes (keep it that way: a release made by hand and published before its assets breaks that order). Only this job has `contents: write`, and its checkout keeps no credentials. Consumers pin the binary's sha256, so a published tag or asset is never moved, deleted or replaced: a fix is a new tag.

Actions are pinned to commit SHAs with the tag in a comment. Bump the SHA and the comment together, and the gitleaks version and its archive's sha256 together.

## Gotchas

- **HAProxy keeps agent-set state.** A dead agent leaves a `drain` in place, and a `DRAIN` server takes nothing even when its peer is `DOWN`. Every change keeps three properties, each with tests in `internal/steer`, `internal/agent` and `internal/daemon`: a node drains only while another node that stays ready is `UP` on every backend, in a scrape that started more than `haproxy.agent_inter` after that node's own drain last ended (HAProxy applies a reply only at the next agent check); start-up answers `ready 100%`; the stop hold answers `ready 100%` for longer than `haproxy.agent_inter`.
- **Never send `0%`.** An agent weight of `0%` acts as a drain without the guard. `steer.min_weight_percent` is validated to `[1, 100]`.
- **Replies need a line end.** HAProxy 3.0 ignores a reply with no CR or LF.
- **Unknown inputs are not bad.** A failed or stale LocalAPI read or scrape, or a probe without enough samples, must never drain a node or keep one drained.
- **The state file pairs counters with totals.** Saving the ledger's totals without the counters they were computed from would double-count or lose traffic after a restart.
- **Public repository.** No real addresses, host or provider names, or caps anywhere: code, tests, fixtures, examples, docs, commits or pull requests. Fixtures use 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24, 2001:db8::/32 and names like `node-a`.
