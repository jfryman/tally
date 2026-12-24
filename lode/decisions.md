# tally: decisions

| date | decision | why |
|---|---|---|
| 2026-12-11 | A separate service, not tools on a document indexer | tally needs a store with history and (later) leases and gated writes; a read-only doc index must stay read-only. The indexer can become a connector instead. |
| 2026-12-11 | Go, single static binary | parity with sibling tools; a single binary + distroless image is easy to run anywhere; no runtime advantage for Python found. |
| 2026-12-11 | SQLite (WAL) on a block volume, with backups; pure-Go driver `modernc.org/sqlite` | one writer, ~1k rows; CGO-free static builds for multi-arch. Not on NFS (SQLite locking). Postgres only if multi-writer is ever needed. |
| 2026-12-11 | Public from day one; images built by GitHub Actions to GHCR | the project is environment-agnostic; site setups live in `examples/` and in the deploying repo. |
| 2026-12-11 | Read-only in P0; writes (comments, labels, close) only later, behind a policy, as proposals | a tool that edits trackers needs an audit trail and approval first. |
| 2026-12-11 | GitLab "human activity" = newest non-system, non-bot note, else creation | bulk relabels move `updated_at` on every issue and made old ideas look fresh. |
| 2026-12-11 | Bot noise is stored but folded in views | counts stay honest; the next list stays useful. |
| 2026-12-11 | MCP via `github.com/modelcontextprotocol/go-sdk`, stateless streamable HTTP with JSON responses | the maintained SDK; stateless makes it trivial to curl and to run behind any proxy. |
| 2026-12-11 | Dependencies: go-sdk (MCP), modernc sqlite, prometheus client_golang, yaml.v3, OpenTelemetry | each is the standard choice for its job; nothing else. |
| 2026-12-11 | No auth on HTTP/MCP in P0 | read-only data on a trusted network; auth comes with writes (P1+). |
| 2026-12-24 | GitHub App login in tally itself, next to token files; every user makes a private App of their own | no token left to rotate. One public App would let the key of one installation's owner read every other installation. |
| 2026-12-24 | The App is created by GitHub's manifest flow; the key goes to a file or a command's input | nobody has to copy or download a key, or tick the rights by hand. Rights to write can't be asked for. |
| 2026-12-24 | JWT signing with the standard library | one algorithm (RS256), about 20 lines; no new dependency. |
