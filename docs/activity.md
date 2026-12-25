# Quiet GitHub repositories

Set `activity_months: 12` on a GitHub source (the default). Zero disables the
age filter, not archive exclusion. Each sync checks the last push, including
bot pushes, against the sync date minus that many months in UTC. A new push
automatically restores the repository. GitHub search excludes archives;
metadata is checked again before accepting an item.

In a quiet repository, a recent human issue or PR, conversation comment,
inline comment or review keeps **that item** in the queues. This includes
comment edits, not title/body edits or label changes alone. GitHub Bot
accounts, [bot] suffixes and configured bots don't qualify. Configure machine
users in `bots` if GitHub presents them as people.

Quiet items remain open in the database. The digest counts them separately;
run `tally quiet` or GET `/api/view/quiet` to list them. Direct lookup still
works. Next, waiting, stale and bot folds omit them.
Search includes them, marked `quiet` in text and `"quiet": true` in API and MCP results. Source
sync counts include them. No tracker changes or database reset are needed.

## API budget

Search still uses two queries per owner plus pagination and range splits.
One core REST GET per distinct repository with hits (200 at most for 200
repositories, 400/hour at a 30-minute interval). Only recently updated
candidates in quiet repositories need discussion reads: up to one comment
list per issue, three lists per PR, stopping on a human match. Each list is
paged at 100. For 200 repos with one such PR each and single-page lists:
800 core calls/sync, 1,600/hour against a typical authenticated 5,000/hour
shared allowance. More items or pages can exceed it. Metadata, discussion or
rate errors fail the source and retain the previous snapshot; partial search
errors still allow upserting known results without retiring missing items.
