// Package github reads open issues and pull requests for the configured
// owners through the GitHub search API. Optional: without a token the source
// is disabled and its items are left as they were.
package github

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/githubapp"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/normalize"
)

// DefaultAPI is api.github.com; a source's url overrides it (GHES).
const DefaultAPI = "https://api.github.com"

// User is a GitHub user reference.
type User struct {
	Login string `json:"login"`
}

// Issue is a search result: an issue, or a PR when PullRequest is set.
type Issue struct {
	Number        int       `json:"number"`
	Title         string    `json:"title"`
	Body          string    `json:"body"`
	State         string    `json:"state"`
	Draft         bool      `json:"draft"`
	HTMLURL       string    `json:"html_url"`
	RepositoryURL string    `json:"repository_url"`
	Labels        []Label   `json:"labels"`
	User          User      `json:"user"`
	Assignees     []User    `json:"assignees"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	PullRequest   *struct {
		HTMLURL string `json:"html_url"`
	} `json:"pull_request"`
}

// Label is a GitHub label.
type Label struct {
	Name string `json:"name"`
}

type searchPage struct {
	TotalCount int     `json:"total_count"`
	Items      []Issue `json:"items"`
}

// Normalize maps a search result onto an Item.
func Normalize(c *config.Config, source string, in Issue) model.Item {
	repo := repoOf(in.RepositoryURL)
	kind, sep := model.KindIssue, "#"
	if in.PullRequest != nil {
		kind = model.KindMR
	}
	st := model.StateOpen
	if in.Draft {
		st = model.StateDraft
	}
	ref := fmt.Sprintf("%s%s%d", repo, sep, in.Number)
	it := model.Item{
		Key: source + ":" + ref, Source: source, Kind: kind, Project: repo, Ref: ref, URL: in.HTMLURL,
		Title: in.Title, Excerpt: normalize.Excerpt(in.Body, 200), State: st,
		Author: in.User.Login, Created: in.CreatedAt.UTC(), Updated: in.UpdatedAt.UTC(), LastHumanActivity: in.UpdatedAt.UTC(),
	}
	for _, l := range in.Labels {
		it.Labels = append(it.Labels, l.Name)
	}
	for _, a := range in.Assignees {
		it.Assignees = append(it.Assignees, a.Login)
	}
	normalize.Apply(c, &it)
	return it
}

// repoOf turns https://api.github.com/repos/owner/repo into owner/repo.
func repoOf(u string) string {
	if i := strings.Index(u, "/repos/"); i >= 0 {
		return u[i+len("/repos/"):]
	}
	return u
}

// Connector reads GitHub.
type Connector struct {
	cfg *config.Config
	src config.Source
	cl  *connector.Client
}

// New builds the connector; ErrDisabled when an optional source has no token
// (or no App key).
func New(c *config.Config, s config.Source) (*Connector, error) {
	auth := s.Auth("Bearer ")
	_, err := s.Token()
	if s.App != nil {
		_, err = s.App.Key()
	}
	if err != nil {
		if s.Optional {
			return nil, fmt.Errorf("%w: %s: %v", connector.ErrDisabled, s.Name, err)
		}
		return nil, fmt.Errorf("%s: token: %w", s.Name, err)
	}
	base := s.URL
	if base == "" {
		base = DefaultAPI
	}
	if s.App != nil {
		app := githubapp.New(base, s.App.ID, s.App.InstallationID, s.App.Key)
		auth = func(ctx context.Context) (string, error) {
			tok, err := app.Token(ctx)
			return "Bearer " + tok, err
		}
	}
	cl := connector.NewClient(base, "Authorization", auth)
	return &Connector{cfg: c, src: s, cl: cl}, nil
}

// Name is the configured source name.
func (g *Connector) Name() string { return g.src.Name }

// Fetch lists open issues and PRs for every owner (search caps at 1000 per
// owner and kind). GitHub refuses a search for both at once (422) from a
// fine-grained token or an App.
func (g *Connector) Fetch(ctx context.Context, _ map[string]connector.Prev) ([]model.Item, error) {
	var items []model.Item
	for _, owner := range g.src.Owners {
		for _, kind := range []string{"issue", "pull-request"} {
			q := url.QueryEscape(fmt.Sprintf("user:%s is:open archived:false is:%s", owner, kind))
			u := "/search/issues?per_page=100&q=" + q
			for page := 0; u != "" && page < 10; page++ {
				var p searchPage
				next, err := g.cl.Get(ctx, u, &p)
				if err != nil {
					return nil, fmt.Errorf("search %s of %s: %w", kind, owner, err)
				}
				for _, in := range p.Items {
					items = append(items, Normalize(g.cfg, g.src.Name, in))
				}
				u = next
			}
		}
	}
	return items, nil
}
