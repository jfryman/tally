# tally: architecture

```mermaid
flowchart LR
  GL[GitLab API] --> C1[gitlab connector]
  GH[GitHub search API] --> C2[github connector]
  MD[plan files: dir or GitLab repos] --> C3[markdown connector]
  C1 & C2 & C3 --> N[normalize + score]
  N --> S[(SQLite: items, links, annotations, events, sync_runs)]
  S --> V[views: next, waiting, stale, search, bots]
  V --> CLI[CLI] & API[HTTP /api] & MCP[MCP /mcp] & D[digest]
```

## Packages

| package | role |
|---|---|
| `cmd/tally` | main; version via `-ldflags -X main.version` |
| `internal/config` | YAML config (unknown keys are errors), token files/env, human/agent/bot lookups |
| `internal/model` | `Item` and its content `Hash()` (sorted lists, UTC times; derived fields excluded) |
| `internal/connector` | HTTP client (Link-header pagination, spans), `ParallelMap`, `Prev`, `ErrDisabled` |
| `internal/connector/{gitlab,github,markdown}` | fetch + pure `Normalize*` functions (fixtures in `testdata/`) |
| `internal/githubapp` | sign in as a GitHub App (JWT, installation tokens, renewal); create one by the manifest flow |
| `internal/fakegithub` | stand-in for GitHub's App API, tests only |
| `internal/normalize` | label conventions -> priority fields; agent MR -> waiting on reviewer/owner; size guess |
| `internal/score` | `Score`, `Impact`, `Urgency`, `Effort`, `Stale`: pure functions of item, time, weights |
| `internal/store` | SQLite (modernc, WAL), migrations, `Sync`, `Rescore`, runs, `Backup` (VACUUM INTO) + `Check` |
| `internal/syncer` | runs every source, records runs, Prometheus sync metrics; one failing source never stops the others |
| `internal/views` | next / waiting / stale / search (includes marked quiet items) / lookup / bot folds / counts |
| `internal/digest` | Markdown rendering; every item `[ref](url) title` with escaping |
| `internal/server` | `serve`: scheduler, HTTP mux, MCP server (go-sdk, stateless streamable HTTP, JSON responses) |
| `internal/cli` | commands; read views local or `--server` remote |
| `internal/telemetry` | OTel setup from `OTEL_*` env (copied from molt) |

## Connectors

| kind | reads | human activity | notes |
|---|---|---|---|
| gitlab | `/issues` + `/merge_requests` (`scope=all`, or per group), state opened | newest human note per issue (`human_activity: notes`), fetched only when `updated_at` moved | `blocking_issues_count` -> unblocks boost; `due_date` -> due |
| github | `/search/issues?q=user:<owner> is:open archived:false is:<issue or pull-request>`, separate kinds per owner; follow Link pagination; split overflowing searches into disjoint creation-time ranges; pace search to <30/min; [repository activity](../docs/activity.md) via metadata and recent discussions | `updated_at` | optional: no token = disabled, items untouched |
| markdown | files under `paths` (top level unless `recursive`), from `dir` or GitLab `project` (`*` = every project) | file mtime / last commit | frontmatter `status impact urgency size blocked_on agent_ok due title`; status "done…" skips the file; "awaiting/needs/for <person>", "for review" -> waiting; "blocked" -> external; refs `group/repo#N` -> links. GitLab blobs cached by blob id across syncs |

## Scoring

`score = I × U ÷ E + boosts`, rounded to 2 places.
- I: label, else security 3, idea 1, else 2.
- U: due ≤30 d 3, ≤60 d 2 (beats a label); label; MR 2; human activity ≤14 d 2; else 1.
- E: `score.effort[size]` (S 1, M 2, L 4).
- Boosts: asked, promised, unblocks (>0), agent_ok; weights in config.
Rescored at every sync (due dates move urgency).

## Store and sync

- `items(key, …, hash, data JSON, first_seen, changed_at, gone_at)`; `links(from_key, to_ref, kind, origin)`; `annotations` (P1); `events` (append-only: added/changed/gone/back); `sync_runs`.
- Sync per source in one transaction: insert new, update changed (hash differs or was gone), only rescore unchanged, mark missing gone. Two syncs of the same data leave items, links and events byte-identical (test `TestSyncIdempotent`).
- A failing or disabled source records a run and leaves its items alone, except
  GitHub partial snapshots: returned items are upserted, absent ones are not
  marked gone, and the source still reports an error (including a range still
  over the search cap at one second).

## Metrics

`tally_sync_last_success_timestamp_seconds{source}`, `tally_sync_last_status{source}`, `tally_sync_failures_total{source}`, `tally_sync_duration_seconds{source}`, `tally_source_items{source}`, `tally_source_enabled{source}`, `tally_items{view}`, `tally_build_info{version}`, plus Go/process collectors.

## Logins

- `connector.Client` asks for the login on **every request** (`Auth`). Connectors live as long as the process, so nothing else notices a renewed token file.
- GitHub App (`githubapp.App`): a token is renewed when 15 minutes or less are left; if that fails, the last one is used until its end. The key file is read for each new token. Only `Rights` are asked for (metadata, issues, pull requests: read). Without `installation_id` the App must be installed exactly once.
- `github-app create` (`githubapp.Creator`): a page at an unguessable path with one form -> GitHub -> `created?code=&state=` -> the code is exchanged for the key. The key is thrown away if the App has another owner, a right nobody asked for, or events. It is stored **before** the browser goes on to the installation; if storing fails it stays in memory and a reload tries again. The command is run a second time with `installation_id`.
- Its errors hold path, status and GitHub's message only: the manifest code is masked, and a store command's output is hidden when it holds a part of the key.

## Security

Read-only tokens; tokens only from files/env, never in argv, logs or errors (HTTP errors carry path + status only). The HTTP API and MCP have no auth: deploy on a trusted network.
