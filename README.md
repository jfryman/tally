# tally

One scored list of open work, wherever the work lives.

tally reads open issues and merge/pull requests from GitLab and GitHub, and plan
files (markdown with optional frontmatter) from a directory or from GitLab
repositories. It normalises them into one model, scores each item
(impact × urgency ÷ effort + boosts), and answers the questions people and
agents ask every day:

- **What's next?** the top N unblocked, non-stale items;
- **What's waiting on me?** decisions, plans awaiting a person, and agent-opened MRs waiting on review;
- **What's gone stale?** nothing human has happened for `stale_days`;
- **What's noise?** bot dashboards and dependency MRs, folded to one line per repo.

tally is **read-only**: it never writes to a source. Every item links back to where it lives.

## Interfaces

| | |
|---|---|
| CLI | `tally sync`, `tally next`, `tally waiting [who]`, `tally stale`, `tally search`, `tally show <id>`, `tally digest` |
| Server | `tally serve`: syncs every `sync_interval`; `/healthz`, `/metrics` (Prometheus), `/api/view/{next,waiting,stale,search}`, `/api/item`, `/api/digest` |
| MCP | streamable HTTP at `/mcp`: `tally_next`, `tally_waiting_on`, `tally_item`, `tally_search`, `tally_stale`, `tally_digest` |
| Digest | Markdown with a clickable link for every item (`tally digest`, `/api/digest`, `tally_digest`) |

Read views also work against a running server: `tally --server http://tally:8080 next`.

## Quick start

```sh
go install github.com/jfryman/tally/cmd/tally@latest
GITLAB_TOKEN=... tally --config examples/minimal/tally.yaml sync
tally --config examples/minimal/tally.yaml next
```

Container: `ghcr.io/jfryman/tally:<version>` (linux/amd64, linux/arm64; distroless, non-root).
Config reference: [examples/homelab/tally.yaml](examples/homelab/tally.yaml).
GitHub without a token to rotate: [docs/github-app.md](docs/github-app.md).

## Scoring

`score = Impact × Urgency ÷ Effort + boosts`

- **Impact** 1-3 (label `impact::N`; security 3, idea 1, else 2).
- **Urgency** 1-3 (a due date ≤30 days is 3, ≤60 is 2; label `urgency::N`; an open MR or human activity in 14 days is 2; else 1).
- **Effort** from size (`size::S|M|L`, else a guess): S=1, M=2, L=4.
- **Boosts**: asked (+2), promised (+1), unblocks another item (+2), an agent can finish it (+1). Labels for each are configurable.
- **Gates**: blocked items go to the waiting view, stale items to the stale view; neither appears in next.

`tally show <id>` prints the arithmetic for any item.

## Storage

SQLite (WAL, pure Go, no CGO). Sync is idempotent: items are upserted by key
with a content hash, and an item that disappears from its source is marked
gone, never deleted. `tally backup out.db` writes a consistent copy and checks
its integrity; `tally check out.db` verifies a copy.

## Telemetry

OpenTelemetry traces (one per sync, per source, per HTTP call to a source) are
off unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set.

## Status

P0: read-only aggregation, scoring, views, CLI, MCP, digest. Planned: leases for
agents, evidence-checked close proposals, webhooks, a read-only web view
([lode/plans/README.md](lode/plans/README.md)).

## License

MIT
