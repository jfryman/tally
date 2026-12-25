// Package views derives the lists people and agents ask for from the live
// item set: next-N, waiting-on-<who>, stale, bots, search, lookup.
package views

import (
	"sort"
	"strings"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/score"
)

// Filter narrows next.
type Filter struct {
	AgentOnly bool   // only items an agent can finish unattended
	Source    string // only this source
	Kind      string // only this kind
}

// Next returns the top n unblocked, non-stale, non-bot items by score.
// Ideas are left out: they are not work yet.
func Next(c *config.Config, items []model.Item, now time.Time, n int, f Filter) []model.Item {
	var out []model.Item
	for _, it := range items {
		if it.Quiet {
			continue
		}
		if it.Bot || it.BlockedOn != "" || it.Kind == model.KindIdea || score.Stale(c, it, now) {
			continue
		}
		if f.AgentOnly && !it.AgentOK {
			continue
		}
		if f.Source != "" && it.Source != f.Source {
			continue
		}
		if f.Kind != "" && it.Kind != f.Kind {
			continue
		}
		out = append(out, it)
	}
	sortByScore(out)
	return limit(out, n)
}

// WaitingOn returns items blocked on who (a tally name or a source username),
// highest score first. Bots are never waiting on a person.
func WaitingOn(c *config.Config, items []model.Item, who string) []model.Item {
	if h := c.HumanOf(who); h != "" {
		who = h
	}
	var out []model.Item
	for _, it := range items {
		if it.Quiet {
			continue
		}
		if !it.Bot && strings.EqualFold(it.BlockedOn, who) {
			out = append(out, it)
		}
	}
	sortByScore(out)
	return out
}

// Stale returns non-bot items with no human activity for StaleDays, oldest first.
func Stale(c *config.Config, items []model.Item, now time.Time) []model.Item {
	var out []model.Item
	for _, it := range items {
		if it.Quiet {
			continue
		}
		if !it.Bot && score.Stale(c, it, now) {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return activity(out[i]).Before(activity(out[j])) })
	return out
}

// Fold is bot noise for one project, folded to one line.
type Fold struct {
	Source   string `json:"source"`
	Project  string `json:"project"`
	Count    int    `json:"count"`
	Security int    `json:"security"`
	URL      string `json:"url"` // the dashboard issue if any, else the first item
}

// Bots folds bot items to one entry per source+project.
func Bots(items []model.Item) []Fold {
	m := map[string]*Fold{}
	var keys []string
	for _, it := range items {
		if it.Quiet {
			continue
		}
		if !it.Bot {
			continue
		}
		k := it.Source + "|" + it.Project
		f, ok := m[k]
		if !ok {
			f = &Fold{Source: it.Source, Project: it.Project, URL: it.URL}
			m[k] = f
			keys = append(keys, k)
		}
		f.Count++
		if it.Security {
			f.Security++
		}
		if it.Kind == model.KindIssue { // the dashboard is the better landing page
			f.URL = it.URL
		}
	}
	sort.Strings(keys)
	out := make([]Fold, 0, len(keys))
	for _, k := range keys {
		out = append(out, *m[k])
	}
	return out
}

// Search matches every word of q against ref, title, project, labels and excerpt.
func Search(items []model.Item, q string, n int) []model.Item {
	words := strings.Fields(strings.ToLower(q))
	var out []model.Item
	for _, it := range items {
		if it.Quiet {
			continue
		}
		hay := strings.ToLower(it.Ref + " " + it.Title + " " + it.Project + " " + strings.Join(it.Labels, " ") + " " + it.Excerpt)
		ok := len(words) > 0
		for _, w := range words {
			if !strings.Contains(hay, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, it)
		}
	}
	sortByScore(out)
	return limit(out, n)
}

// Lookup finds an item by key, ref or URL.
func Lookup(items []model.Item, id string) (model.Item, bool) {
	id = strings.TrimSpace(id)
	for _, it := range items {
		if it.Key == id || it.Ref == id || it.URL == id {
			return it, true
		}
	}
	return model.Item{}, false
}

// Counts per source (live, non-bot / bot).
type Count struct {
	Source string `json:"source"`
	Items  int    `json:"items"`
	Bots   int    `json:"bots"`
}

// CountBySource tallies items per source.
func CountBySource(items []model.Item) []Count {
	m := map[string]*Count{}
	for _, it := range items {
		c, ok := m[it.Source]
		if !ok {
			c = &Count{Source: it.Source}
			m[it.Source] = c
		}
		if it.Bot {
			c.Bots++
		} else {
			c.Items++
		}
	}
	var out []Count
	for _, c := range m {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

func activity(it model.Item) time.Time {
	if !it.LastHumanActivity.IsZero() {
		return it.LastHumanActivity
	}
	return it.Created
}

func sortByScore(s []model.Item) {
	sort.SliceStable(s, func(i, j int) bool {
		if s[i].Score != s[j].Score {
			return s[i].Score > s[j].Score
		}
		if !s[i].Updated.Equal(s[j].Updated) {
			return s[i].Updated.After(s[j].Updated)
		}
		return s[i].Key < s[j].Key
	})
}

func limit(s []model.Item, n int) []model.Item {
	if n > 0 && len(s) > n {
		return s[:n]
	}
	return s
}

// Quiet lists open items held out of the normal queues.
func Quiet(items []model.Item) []model.Item {
	var out []model.Item
	for _, it := range items {
		if it.Quiet {
			out = append(out, it)
		}
	}
	return out
}
