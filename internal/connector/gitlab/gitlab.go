// Package gitlab reads open issues and merge requests from a GitLab instance
// (every project the read_api token can see, or the configured groups).
package gitlab

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/normalize"
)

// User is a GitLab user reference.
type User struct {
	Username string `json:"username"`
}

// Issue is the subset of the GitLab issue payload tally reads.
type Issue struct {
	ID          int    `json:"id"`
	IID         int    `json:"iid"`
	ProjectID   int    `json:"project_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	State       string `json:"state"`
	WebURL      string `json:"web_url"`
	References  struct {
		Full string `json:"full"`
	} `json:"references"`
	Labels              []string  `json:"labels"`
	Author              User      `json:"author"`
	Assignees           []User    `json:"assignees"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	DueDate             string    `json:"due_date"`
	BlockingIssuesCount int       `json:"blocking_issues_count"`
	UserNotesCount      int       `json:"user_notes_count"`
}

// MR is the subset of the GitLab merge request payload tally reads.
type MR struct {
	IID         int    `json:"iid"`
	ProjectID   int    `json:"project_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	State       string `json:"state"`
	Draft       bool   `json:"draft"`
	WebURL      string `json:"web_url"`
	References  struct {
		Full string `json:"full"`
	} `json:"references"`
	Labels              []string  `json:"labels"`
	Author              User      `json:"author"`
	Assignees           []User    `json:"assignees"`
	Reviewers           []User    `json:"reviewers"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	DetailedMergeStatus string    `json:"detailed_merge_status"`
}

// Note is an issue comment.
type Note struct {
	System    bool      `json:"system"`
	Author    User      `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// NormalizeIssue maps a GitLab issue onto an Item. lastHuman is the newest
// human (non-system, non-bot) note time, or zero if unknown.
func NormalizeIssue(c *config.Config, source string, in Issue, lastHuman time.Time) model.Item {
	it := model.Item{
		Key: source + ":" + in.References.Full, Source: source, Kind: model.KindIssue,
		Project: projectOf(in.References.Full, "#"), Ref: in.References.Full, URL: in.WebURL,
		Title: in.Title, Excerpt: normalize.Excerpt(in.Description, 200), State: model.StateOpen,
		Labels: in.Labels, Author: in.Author.Username, Assignees: names(in.Assignees),
		Created: in.CreatedAt.UTC(), Updated: in.UpdatedAt.UTC(), Unblocks: in.BlockingIssuesCount,
	}
	// Human activity: newest human note, else creation (updated_at moves on
	// bulk relabels and bot edits, so it isn't trusted on its own).
	it.LastHumanActivity = it.Created
	if lastHuman.After(it.LastHumanActivity) {
		it.LastHumanActivity = lastHuman.UTC()
	}
	if in.DueDate != "" {
		if d, err := time.Parse("2006-01-02", in.DueDate); err == nil {
			it.Due = &d
		}
	}
	normalize.Apply(c, &it)
	return it
}

// NormalizeMR maps a GitLab merge request onto an Item.
func NormalizeMR(c *config.Config, source string, in MR) model.Item {
	st := model.StateOpen
	if in.Draft {
		st = model.StateDraft
	}
	it := model.Item{
		Key: source + ":" + in.References.Full, Source: source, Kind: model.KindMR,
		Project: projectOf(in.References.Full, "!"), Ref: in.References.Full, URL: in.WebURL,
		Title: in.Title, Excerpt: normalize.Excerpt(in.Description, 200), State: st,
		Labels: in.Labels, Author: in.Author.Username, Assignees: names(in.Assignees), Reviewers: names(in.Reviewers),
		Created: in.CreatedAt.UTC(), Updated: in.UpdatedAt.UTC(), LastHumanActivity: in.UpdatedAt.UTC(),
	}
	normalize.Apply(c, &it)
	return it
}

// Connector reads a GitLab instance.
type Connector struct {
	cfg *config.Config
	src config.Source
	cl  *connector.Client
}

// New builds the connector; ErrDisabled when an optional source has no token.
func New(c *config.Config, s config.Source) (*Connector, error) {
	if _, err := s.Token(); err != nil {
		if s.Optional {
			return nil, fmt.Errorf("%w: %s: %v", connector.ErrDisabled, s.Name, err)
		}
		return nil, fmt.Errorf("%s: token: %w", s.Name, err)
	}
	return &Connector{cfg: c, src: s, cl: connector.NewClient(strings.TrimRight(s.URL, "/")+"/api/v4", "PRIVATE-TOKEN", s.Auth(""))}, nil
}

// Name is the configured source name.
func (g *Connector) Name() string { return g.src.Name }

// Fetch lists open issues and MRs.
func (g *Connector) Fetch(ctx context.Context, prev map[string]connector.Prev) ([]model.Item, error) {
	var issues []Issue
	var mrs []MR
	scopes := []string{""}
	if len(g.src.Groups) > 0 {
		scopes = g.src.Groups
	}
	for _, grp := range scopes {
		base := ""
		if grp != "" {
			base = "/groups/" + url.PathEscape(grp)
		}
		is, err := connector.GetAll[Issue](ctx, g.cl, base+"/issues?state=opened&scope=all&per_page=100", 0)
		if err != nil {
			return nil, fmt.Errorf("issues: %w", err)
		}
		issues = append(issues, is...)
		ms, err := connector.GetAll[MR](ctx, g.cl, base+"/merge_requests?state=opened&scope=all&per_page=100", 0)
		if err != nil {
			return nil, fmt.Errorf("merge requests: %w", err)
		}
		mrs = append(mrs, ms...)
	}
	items := make([]model.Item, 0, len(issues)+len(mrs))
	humans, err := connector.ParallelMap(ctx, 6, issues, func(ctx context.Context, in Issue) (time.Time, error) {
		if g.src.HumanActivity != "notes" || in.UserNotesCount == 0 {
			return time.Time{}, nil
		}
		key := g.src.Name + ":" + in.References.Full
		if p, ok := prev[key]; ok && p.Updated.Equal(in.UpdatedAt.UTC()) {
			return p.LastHuman, nil // unchanged since last sync: reuse
		}
		return g.lastHumanNote(ctx, in)
	})
	if err != nil {
		return nil, err
	}
	for i, in := range issues {
		items = append(items, NormalizeIssue(g.cfg, g.src.Name, in, humans[i]))
	}
	for _, m := range mrs {
		items = append(items, NormalizeMR(g.cfg, g.src.Name, m))
	}
	return items, nil
}

func (g *Connector) lastHumanNote(ctx context.Context, in Issue) (time.Time, error) {
	var notes []Note
	_, err := g.cl.Get(ctx, fmt.Sprintf("/projects/%d/issues/%d/notes?sort=desc&order_by=created_at&per_page=50", in.ProjectID, in.IID), &notes)
	if err != nil {
		return time.Time{}, err
	}
	return LastHuman(g.cfg, notes), nil
}

// LastHuman returns the newest note by a human (not system, not a bot).
func LastHuman(c *config.Config, notes []Note) time.Time {
	var t time.Time
	for _, n := range notes {
		if n.System || c.IsBot(n.Author.Username) {
			continue
		}
		if n.CreatedAt.After(t) {
			t = n.CreatedAt
		}
	}
	return t.UTC()
}

func names(us []User) []string {
	var out []string
	for _, u := range us {
		out = append(out, u.Username)
	}
	return out
}

func projectOf(ref, sep string) string {
	if i := strings.LastIndex(ref, sep); i > 0 {
		return ref[:i]
	}
	return ref
}
