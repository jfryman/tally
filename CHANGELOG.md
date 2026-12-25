# Changelog

## v0.3.0 (2026-12-24)

- GitHub: omit quiet repositories from work queues by default. Search still finds and marks quiet items. See [activity_months and tally quiet](docs/activity.md).

## v0.2.0 (2026-12-24)

- GitHub source: sign in as a GitHub App (`app: {id, key_file}`). tally makes
  and renews the hour-long, read-only token by itself.
- `tally github-app create` makes a private, read-only App by GitHub's manifest
  flow and hands the key to a file or a command, never to the screen;
  `tally github-app show` prints an App's rights and installations. Guide:
  `docs/github-app.md`.
- GitHub search follows all pages and partitions large result sets by creation
  time. Failed searches keep successful updates and never mark missing items
  gone from a partial snapshot.
- Fixed: the GitHub source failed with 422 for fine-grained tokens. Issues and
  pull requests are now searched one after the other.
- Fixed: a token that was replaced in its file was not used until a restart
  (every source with `token_file`).

## v0.1.0 (2026-12-11)

First release (P0, read-only).

- Connectors: GitLab issues + merge requests, GitHub issues + pull requests
  (search API, optional), markdown plan files from a directory or GitLab
  repositories (one project or every project).
- Normalised item model in SQLite with migrations, idempotent sync, gone
  marking, an event log and per-source sync runs.
- Scoring as code (impact × urgency ÷ effort + boosts) with explanations.
- Views: next, waiting-on, stale, search, bot folding.
- `tally serve` (scheduler, /healthz, /metrics, read-only API, MCP over
  streamable HTTP), CLI, Markdown digest, `backup` / `check`.
- OpenTelemetry tracing, off unless configured.
