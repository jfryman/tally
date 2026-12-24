package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSearchPartitionsAndPaginates(t *testing.T) {
	// Model the REST response: report >1000 at root, and give each
	// non-overlapping child 550 rows with recorded API Link semantics.
	ctx := context.Background()
	calls := 0
	got := map[int]bool{}
	err := walkSearch(ctx, "user:example is:issue", 0, 9, false,
		func(_ context.Context, path string, p *searchPage) (string, error) {
			calls++
			u, err := url.Parse(path)
			if err != nil {
				return "", err
			}
			q := u.Query()
			base := 1
			switch q.Get("q") {
			case "user:example is:issue":
				p.TotalCount = 1100
				return "", nil
			case "user:example is:issue created:1970-01-01T00:00:00Z..1970-01-01T00:00:04Z":
			case "user:example is:issue created:1970-01-01T00:00:05Z..1970-01-01T00:00:09Z":
				base = 551
			default:
				t.Fatalf("unexpected query %q", q.Get("q"))
			}
			offset, _ := strconv.Atoi(q.Get("offset"))
			p.TotalCount = 550
			for i := offset; i < min(offset+100, 550); i++ {
				p.Items = append(p.Items, Issue{Number: base + i})
			}
			if offset+100 < 550 {
				q.Set("offset", strconv.Itoa(offset+100))
				u.RawQuery = q.Encode()
				return u.String(), nil
			}
			return "", nil
		}, func(issue Issue) {
			if got[issue.Number] {
				t.Errorf("duplicate %d", issue.Number)
			}
			got[issue.Number] = true
		})
	if len(got) != 1100 || calls != 13 || err != nil {
		t.Fatalf("got %d records, %d calls, err=%v", len(got), calls, err)
	}
}

func TestSearchReturnsRowsBeforeFailedPage(t *testing.T) {
	failure := errors.New("HTTP 503")
	var n int
	err := walkSearch(context.Background(), "is:issue", 0, 1, false, func(_ context.Context, path string, p *searchPage) (string, error) {
		if strings.Contains(path, "page=2") {
			return "", failure
		}
		p.TotalCount, p.Items = 2, []Issue{{Number: 1}}
		return "/search/issues?page=2", nil
	}, func(Issue) { n++ })
	if !errors.Is(err, failure) || n != 1 {
		t.Fatal(fmt.Errorf("got %d rows and %w", n, err))
	}
}

func TestSearchPacerDeadline(t *testing.T) {
	p := &searchPacer{}
	if err := p.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := p.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait should exceed deadline: %v", err)
	}
	if 29*searchSpacing <= time.Minute {
		t.Fatal("30 requests can start within one minute")
	}
}
