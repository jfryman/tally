---
owns: tally, tally connectors, tally scoring, tally views, tally digest, tally mcp server, tally releases
not-owns: a deployment's config, tokens and backups -> the repo that deploys tally; the trackers' own data -> each tracker
---
# tally: summary

tally keeps one scored list of open work across trackers and plan files. It
reads GitLab issues and MRs, GitHub issues and PRs, and markdown plan files
(from a directory or from GitLab repositories), normalises them into one item
model in SQLite, scores each item (impact × urgency ÷ effort + boosts), and
serves views: next, waiting-on-a-person, stale, search, bot noise folded per
repo. People use the CLI and a Markdown digest; agents use the MCP server.
tally never writes to a source; every item links back to where it lives.

## Current state (2026-12-11)

- **v0.1.0 (P0)**: connectors (gitlab, github optional, markdown dir/gitlab),
  store with migrations + idempotent sync + gone marking + events + sync runs,
  scoring with explanations, views, CLI, `serve` (scheduler, /healthz,
  /metrics, read-only API, MCP over streamable HTTP), digest, backup/check,
  OTel tracing (off unless configured).
- **After v0.1.0 (unreleased, 2026-12-24)**: GitHub App login, `github-app create` and `show`; token files are read on every request.
- Image `ghcr.io/<owner>/tally`, built by GitHub Actions on `v*` tags.
- Not yet: OpenClaw-automation and deferred-promise connectors, leases,
  close proposals, webhooks, web view ([plans/README.md](plans/README.md)).

Design origin: a one-time backlog census across ten places (about 730 open
items, about 300 real work, the rest bot noise) showed the pile was mostly
"waiting", not "undone", and that label scans missed both. See
[decisions.md](decisions.md).
