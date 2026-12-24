# tally: terminology

- **item** - one unit of open work: an issue, an MR/PR, or a plan file. Key `<source>:<native ref>`.
- **source** - one configured connector instance (`name`, `kind`); kinds: `gitlab`, `github`, `markdown`.
- **ref** - the short human reference: `group/repo#12`, `group/repo!41`, `owner/repo#88`, `plans/active/x.md`, `group/repo:lode/plans/x.md`.
- **sync** - one pass over every source; per source it upserts items by key + content hash and marks missing ones gone.
- **gone** - an item no longer open in its source. Kept in the store with `gone_at`; it comes back if it reappears.
- **score** - `Impact × Urgency ÷ Effort + boosts` (scoring in [architecture.md](architecture.md)); `score_explain` shows the arithmetic.
- **owner** - the default human for waiting-on views (config `owner`).
- **humans** - tally name -> usernames on each source, so `waiting sam` finds `sam` on GitLab and `sam-gh` on GitHub.
- **agent** - a username whose open, non-draft MRs wait on a human review (config `agents`).
- **blocked_on** - who an item waits on: a human's tally name, or `external`. Blocked items never appear in next.
- **stale** - no human activity for `stale_days` (default 60). For GitLab issues "human activity" is the newest non-system, non-bot note, else creation: `updated_at` moves on bulk relabels.
- **bot noise** - items by a configured bot or with a bot title (`Dependency Dashboard`); folded to one line per repo.
- **next** - top N items that are not bot noise, not blocked, not stale, not ideas.
- **digest** - the Markdown summary: next 10, waiting on the owner, stale count, bot folds, source status.
- **App** - a GitHub App: an identity of its own on GitHub, with a private key. Its **installation** on an account decides what it can read; an **installation token** lives one hour.
