package github

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jfryman/tally/internal/model"
)

type repository struct {
	Archived *bool     `json:"archived"`
	Pushed   time.Time `json:"pushed_at"`
}

// Fetch only repositories with hits, including private ones not in a public
// owner listing. Fail the source atomically if a decision cannot be made.
func (g *Connector) classify(ctx context.Context, items []model.Item, inputs map[string]Issue, now time.Time) ([]model.Item, error) {
	months := 12
	if g.src.ActivityMonths != nil {
		months = *g.src.ActivityMonths
	}
	cutoff := now.AddDate(0, -months, 0)
	repos := map[string]repository{}
	var out []model.Item
	for _, it := range items {
		r, ok := repos[it.Project]
		if !ok {
			if _, err := g.cl.Get(ctx, "/repos/"+it.Project, &r); err != nil {
				return nil, fmt.Errorf("repository %s: %w", it.Project, err)
			}
			if r.Archived == nil || (!*r.Archived && months > 0 && r.Pushed.IsZero()) {
				return nil, fmt.Errorf("incomplete repository metadata for %s", it.Project)
			}
			repos[it.Project] = r
		}
		if *r.Archived {
			continue
		}
		if months > 0 && r.Pushed.Before(cutoff) {
			active, err := g.recent(ctx, inputs[it.Key], cutoff)
			if err != nil {
				return nil, fmt.Errorf("activity %s: %w", it.Ref, err)
			}
			it.Quiet = !active
		}
		out = append(out, it)
	}
	return out, nil
}

type writing struct {
	User      User      `json:"user"`
	Created   time.Time `json:"created_at"`
	Updated   time.Time `json:"updated_at"`
	Submitted time.Time `json:"submitted_at"`
}

func (g *Connector) human(u User) bool {
	return u.Login != "" && u.Type != "Bot" && !strings.HasSuffix(u.Login, "[bot]") && !g.cfg.IsBot(u.Login)
}

// updated_at alone can be a label or bot action. Require authorship.
func (g *Connector) recent(ctx context.Context, in Issue, cutoff time.Time) (bool, error) {
	if !in.CreatedAt.Before(cutoff) && g.human(in.User) {
		return true, nil
	}
	if in.UpdatedAt.Before(cutoff) {
		return false, nil
	}
	base := "/repos/" + repoOf(in.RepositoryURL)
	paths := []string{fmt.Sprintf("%s/issues/%d/comments", base, in.Number)}
	if in.PullRequest != nil {
		pr := fmt.Sprintf("%s/pulls/%d/", base, in.Number)
		paths = append(paths, pr+"comments", pr+"reviews")
	}
	for _, path := range paths {
		for u := path + "?per_page=100"; u != ""; {
			var page []writing
			next, err := g.cl.Get(ctx, u, &page)
			if err != nil {
				return false, err
			}
			for _, w := range page {
				if g.human(w.User) && (!w.Created.Before(cutoff) || !w.Updated.Before(cutoff) || !w.Submitted.Before(cutoff)) {
					return true, nil
				}
			}
			u = next
		}
	}
	return false, nil
}
