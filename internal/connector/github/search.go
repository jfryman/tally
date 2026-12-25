package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/model"
)

const searchCap = 1000

// A little more than 2s between starts leaves room at the rolling minute boundary.
const searchSpacing = 2100 * time.Millisecond

type searchPacer struct {
	mu   sync.Mutex
	next time.Time
}

func (p *searchPacer) wait(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := time.Until(p.next); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.next = time.Now().Add(searchSpacing)
	return nil
}

// Fetch searches kinds separately (required with fine-grained credentials).
// Returning both items and an error indicates an incomplete source snapshot.
func (g *Connector) Fetch(ctx context.Context, _ map[string]connector.Prev) ([]model.Item, error) {
	var items []model.Item
	var failures []error
	inputs := map[string]Issue{}
	seen := make(map[string]bool)
	end := time.Now().Unix()
	for _, owner := range g.src.Owners {
		for _, kind := range []string{"issue", "pull-request"} {
			query := fmt.Sprintf("user:%s is:open archived:false is:%s", owner, kind)
			err := walkSearch(ctx, query, 0, end, false, g.searchPage, func(in Issue) {
				it := Normalize(g.cfg, g.src.Name, in)
				if !seen[it.Key] {
					seen[it.Key] = true
					inputs[it.Key] = in
					items = append(items, it)
				}
			})
			if err != nil {
				failures = append(failures, fmt.Errorf("search %s of %s: %w", kind, owner, err))
			}
		}
	}
	filtered, err := g.classify(ctx, items, inputs, time.Unix(end, 0).UTC())
	if err != nil {
		return nil, err
	}
	items = filtered
	if err := errors.Join(failures...); err != nil {
		return items, &connector.PartialFetchError{Err: err}
	}
	return items, nil
}

func (g *Connector) searchPage(ctx context.Context, u string, p *searchPage) (string, error) {
	if err := g.pace.wait(ctx); err != nil {
		return "", err
	}
	return g.cl.Get(ctx, u, p)
}

type pageGetter func(context.Context, string, *searchPage) (string, error)

// Creation time is stable across updates. Range endpoints are inclusive in
// GitHub search; split on whole seconds without overlapping the children.
func walkSearch(ctx context.Context, query string, lo, hi int64, bounded bool, get pageGetter, emit func(Issue)) error {
	q := query
	if bounded {
		q += " created:" + time.Unix(lo, 0).UTC().Format(time.RFC3339) + ".." + time.Unix(hi, 0).UTC().Format(time.RFC3339)
	}
	u := "/search/issues?per_page=100&sort=created&order=asc&q=" + url.QueryEscape(q)
	fetched, total := 0, 0
	for page := 1; u != "" && page <= 10; page++ {
		var p searchPage
		next, err := get(ctx, u, &p)
		if err != nil {
			return err
		}
		if p.TotalCount > searchCap || p.Incomplete {
			if lo >= hi {
				for _, in := range p.Items {
					emit(in)
				}
				return fmt.Errorf("GitHub search could not enumerate this second (%s)", q)
			}
			mid := lo + (hi-lo)/2
			return errors.Join(walkSearch(ctx, query, lo, mid, true, get, emit),
				walkSearch(ctx, query, mid+1, hi, true, get, emit))
		}
		total = p.TotalCount
		for _, in := range p.Items {
			emit(in)
			fetched++
		}
		u = next
	}
	if u != "" || fetched < total {
		return fmt.Errorf("GitHub search pagination incomplete: received %d of %d", fetched, total)
	}
	return nil
}
