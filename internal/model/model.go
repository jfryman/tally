// Package model is tally's normalised work item: one shape for every source
// (issues, merge/pull requests, plan files). Connectors produce Items; the
// store persists them; score and views read them.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"
)

// Kinds of item.
const (
	KindIssue = "issue"
	KindMR    = "mr"   // merge request / pull request
	KindPlan  = "plan" // a markdown plan file
	KindIdea  = "idea"
)

// States. Only open-ish items are stored; a closed or vanished item is
// marked gone by the store, never deleted.
const (
	StateOpen    = "open"
	StateDraft   = "draft"
	StateIdea    = "idea"
	StateBlocked = "blocked"
)

// Item is one unit of open work. Key is stable per source: "<source>:<native id>".
type Item struct {
	Quiet   bool   `json:"quiet,omitempty"` // Still open; excluded from work queues.
	Key     string `json:"key"`
	Source  string `json:"source"`  // configured source name, e.g. "gitlab"
	Kind    string `json:"kind"`    // issue | mr | plan | idea
	Project string `json:"project"` // group/repo, owner/repo, or plan root
	Ref     string `json:"ref"`     // short human ref: group/repo#3, owner/repo#88, plans/active/x.md
	URL     string `json:"url"`     // always links back to the source
	Title   string `json:"title"`
	Excerpt string `json:"excerpt,omitempty"`
	State   string `json:"state"`

	Labels    []string `json:"labels,omitempty"`
	Author    string   `json:"author,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
	Reviewers []string `json:"reviewers,omitempty"`

	Created           time.Time  `json:"created"`
	Updated           time.Time  `json:"updated"`
	LastHumanActivity time.Time  `json:"last_human_activity"`
	Due               *time.Time `json:"due,omitempty"`

	// Priority fields. 0 / "" means "not set by the source"; score fills defaults.
	Impact    int    `json:"impact,omitempty"`  // 1-3
	Urgency   int    `json:"urgency,omitempty"` // 1-3
	Size      string `json:"size,omitempty"`    // S | M | L
	BlockedOn string `json:"blocked_on,omitempty"`
	AgentOK   bool   `json:"agent_ok,omitempty"`
	Asked     bool   `json:"asked,omitempty"`    // the owner asked for it (e.g. high-priority)
	Promised  bool   `json:"promised,omitempty"` // tracked promise (e.g. a queue label)
	Unblocks  int    `json:"unblocks,omitempty"` // how many other items it blocks
	Bot       bool   `json:"bot,omitempty"`      // bot noise (dependency dashboards, update MRs)
	Security  bool   `json:"security,omitempty"` // security update / label

	Refs []string `json:"refs,omitempty"` // references to other items (e.g. "group/repo#12")

	// Set by score / store.
	Score        float64   `json:"score"`
	ScoreExplain string    `json:"score_explain,omitempty"`
	FirstSeen    time.Time `json:"first_seen,omitempty"`
	LastSeen     time.Time `json:"last_seen,omitempty"`
}

// Hash is a content hash over every source-derived field. Sync compares it to
// decide whether an item changed; derived fields (score, seen times) are excluded.
func (it Item) Hash() string {
	c := it
	c.Score, c.ScoreExplain = 0, ""
	c.FirstSeen, c.LastSeen = time.Time{}, time.Time{}
	c.Labels = sortedCopy(c.Labels)
	c.Assignees = sortedCopy(c.Assignees)
	c.Reviewers = sortedCopy(c.Reviewers)
	c.Refs = sortedCopy(c.Refs)
	c.Created, c.Updated, c.LastHumanActivity = c.Created.UTC(), c.Updated.UTC(), c.LastHumanActivity.UTC()
	if c.Due != nil {
		d := c.Due.UTC()
		c.Due = &d
	}
	b, _ := json.Marshal(c)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:12])
}

// HasLabel reports whether the item carries label l (exact match).
func (it Item) HasLabel(l string) bool {
	for _, x := range it.Labels {
		if x == l {
			return true
		}
	}
	return false
}

func sortedCopy(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}
