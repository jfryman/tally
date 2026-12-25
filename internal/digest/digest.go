// Package digest renders tally's views as Markdown for chat (Slack mrkdwn
// via an agent, or any Markdown viewer). Every item is a clickable link.
package digest

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/views"
)

var mdEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, "`", "\\`", "*", `\*`, "_", `\_`)

// Text escapes Markdown control characters in s.
func Text(s string) string { return mdEscaper.Replace(s) }

// URL makes u safe inside a Markdown link target: spaces and parentheses
// are percent-encoded so the link can't break.
func URL(u string) string {
	if p, err := url.Parse(u); err == nil && p.Scheme != "" {
		u = p.String()
	}
	return strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E").Replace(u)
}

// Link renders "[ref](url) title".
func Link(it model.Item) string {
	return fmt.Sprintf("[%s](%s) %s", Text(it.Ref), URL(it.URL), Text(it.Title))
}

// Line renders one list entry with its score and tags.
func Line(it model.Item) string {
	var tags []string
	if it.Quiet {
		tags = append(tags, "quiet")
	}
	if it.Size != "" {
		tags = append(tags, it.Size)
	}
	if it.State == model.StateDraft {
		tags = append(tags, "draft")
	}
	if it.AgentOK {
		tags = append(tags, "agent")
	}
	if it.Due != nil {
		tags = append(tags, "due "+it.Due.Format("2006-01-02"))
	}
	return fmt.Sprintf("%s (%.1f; %s)", Link(it), it.Score, strings.Join(tags, ", "))
}

// Options for Render.
type Options struct {
	Top        int
	Who        string // waiting-on person; "" = config owner
	MaxWaiting int
}

// Render builds the daily digest: top N, waiting on the owner, stale count,
// folded bot noise, and per-source sync status.
func Render(c *config.Config, items []model.Item, runs []store.Run, now time.Time, o Options) string {
	if o.Top == 0 {
		o.Top = 10
	}
	if o.Who == "" {
		o.Who = c.Owner
	}
	if o.MaxWaiting == 0 {
		o.MaxWaiting = 25
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# tally digest, %s\n\n", now.UTC().Format("2006-01-02 15:04Z"))

	if quiet := views.Quiet(items); len(quiet) > 0 {
		repos := map[string]bool{}
		for _, it := range quiet {
			repos[it.Source+":"+it.Project] = true
		}
		fmt.Fprintf(&b, "Omitted %d open items in %d quiet repos. List with tally quiet.\n\n", len(quiet), len(repos))
	}
	next := views.Next(c, items, now, o.Top, views.Filter{})
	fmt.Fprintf(&b, "## Next %d\n", len(next))
	for i, it := range next {
		fmt.Fprintf(&b, "%d. %s\n", i+1, Line(it))
	}
	if len(next) == 0 {
		b.WriteString("Nothing unblocked.\n")
	}

	if o.Who != "" {
		w := views.WaitingOn(c, items, o.Who)
		fmt.Fprintf(&b, "\n## Waiting on %s (%d)\n", Text(o.Who), len(w))
		for i, it := range w {
			if i == o.MaxWaiting {
				fmt.Fprintf(&b, "- …and %d more (`tally waiting %s`)\n", len(w)-i, o.Who)
				break
			}
			fmt.Fprintf(&b, "- %s\n", Link(it))
		}
	}

	st := views.Stale(c, items, now)
	fmt.Fprintf(&b, "\n## Stale: %d items with no human activity for %d days\n", len(st), c.StaleDays)
	for i, it := range st {
		if i == 3 {
			break
		}
		fmt.Fprintf(&b, "- oldest: %s\n", Link(it))
	}

	folds := views.Bots(items)
	if len(folds) > 0 {
		total, sec := 0, 0
		for _, f := range folds {
			total += f.Count
			sec += f.Security
		}
		fmt.Fprintf(&b, "\n## Bot noise: %d items in %d repos folded (%d security)\n", total, len(folds), sec)
		for _, f := range folds {
			if f.Security > 0 {
				fmt.Fprintf(&b, "- [%s](%s): %d security of %d\n", Text(f.Project), URL(f.URL), f.Security, f.Count)
			}
		}
	}

	if len(runs) > 0 {
		b.WriteString("\n## Sources\n")
		for _, r := range runs {
			age := now.Sub(r.Finished).Round(time.Minute)
			line := fmt.Sprintf("- %s: %s, %d items, %s ago", Text(r.Source), r.Status, r.Items, age)
			if r.Error != "" {
				line += ": " + Text(trim(r.Error, 120))
			}
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// List renders items as a numbered Markdown list.
func List(items []model.Item) string {
	var b strings.Builder
	for i, it := range items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, Line(it))
	}
	if len(items) == 0 {
		b.WriteString("(none)\n")
	}
	return b.String()
}

// Show renders one item in full.
func Show(it model.Item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", Link(it))
	fmt.Fprintf(&b, "- key: `%s` · %s · %s · source %s\n", it.Key, it.Kind, it.State, it.Source)
	fmt.Fprintf(&b, "- score %.2f: %s\n", it.Score, it.ScoreExplain)
	if it.BlockedOn != "" {
		fmt.Fprintf(&b, "- waiting on: %s\n", Text(it.BlockedOn))
	}
	if len(it.Labels) > 0 {
		fmt.Fprintf(&b, "- labels: %s\n", Text(strings.Join(it.Labels, ", ")))
	}
	if !it.LastHumanActivity.IsZero() {
		fmt.Fprintf(&b, "- last human activity: %s\n", it.LastHumanActivity.Format("2006-01-02"))
	}
	if len(it.Refs) > 0 {
		fmt.Fprintf(&b, "- mentions: %s\n", Text(strings.Join(it.Refs, ", ")))
	}
	if it.Excerpt != "" {
		fmt.Fprintf(&b, "\n> %s\n", Text(it.Excerpt))
	}
	return b.String()
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
