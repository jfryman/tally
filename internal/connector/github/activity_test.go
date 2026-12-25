package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/digest"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/testcfg"
	"github.com/jfryman/tally/internal/views"
)

func TestActivity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(-2, 0, 0)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/team/bad":
			http.Error(w, "failed", 403)
		case "/repos/team/missing":
			fmt.Fprint(w, `{}`)
		case "/repos/team/archive":
			fmt.Fprint(w, `{"archived":true}`)
		case "/repos/team/demo/issues/1/comments":
			fmt.Fprint(w, `[{"user":{"login":"robot","type":"Bot"},"created_at":"2025-10-01T00:00:00Z"}]`)
		case "/repos/team/demo/issues/2/comments":
			fmt.Fprint(w, `[{"user":{"login":"someone"},"created_at":"2025-10-01T00:00:00Z"}]`)
		case "/repos/team/demo/issues/3/comments", "/repos/team/demo/pulls/3/comments":
			fmt.Fprint(w, `[]`)
		case "/repos/team/demo/pulls/3/reviews":
			fmt.Fprint(w, `[{"user":{"login":"reviewer"},"submitted_at":"2025-10-01T00:00:00Z"}]`)
		default:
			calls.Add(1)
			fmt.Fprint(w, `{"archived":false,"pushed_at":"2024-06-01T00:00:00Z"}`)
		}
	}))
	defer srv.Close()
	g := Connector{cfg: testcfg.Config(), cl: connector.NewClient(srv.URL, "Authorization", func(context.Context) (string, error) { return "", nil })}
	inputs := map[string]Issue{}
	var items []model.Item
	for i := 1; i <= 4; i++ {
		in := Issue{Number: i, RepositoryURL: "/repos/team/demo", CreatedAt: old, UpdatedAt: now, User: User{Login: "writer"}}
		if i == 3 {
			in.PullRequest = &struct {
				HTMLURL string `json:"html_url"`
			}{}
		}
		if i == 4 {
			in.CreatedAt = now
		}
		it := Normalize(g.cfg, "example", in)
		inputs[it.Key] = in
		items = append(items, it)
	}
	got, err := g.classify(ctx, items, inputs, now)
	if err != nil || calls.Load() != 1 || len(got) != 4 || !got[0].Quiet || len(views.Quiet(got)) != 1 {
		t.Fatalf("activity: %v %v calls=%d", got, err, calls.Load())
	}
	for _, repo := range []string{"bad", "missing"} {
		if _, err := g.classify(ctx, []model.Item{{Project: "team/" + repo}}, nil, now); err == nil {
			t.Fatal(repo)
		}
	}
	for _, months := range []int{0, 24} {
		g.src.ActivityMonths = &months
		got, err = g.classify(ctx, append(items, model.Item{Project: "team/archive"}), inputs, now)
		if err != nil || len(got) != 4 || len(views.Quiet(got)) != 0 {
			t.Fatal(months, err)
		}
	}
	g.src.ActivityMonths = nil
	calls.Store(0)
	var many []model.Item
	for i := range 200 {
		many = append(many, model.Item{Project: fmt.Sprintf("team/r%d", i)})
	}
	got, err = g.classify(ctx, many, nil, now.AddDate(-1, 0, 0))
	if err != nil || calls.Load() != 200 || len(views.Quiet(got)) != 0 {
		t.Fatal(calls.Load(), err)
	}
}

func TestQuietResync(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	c := testcfg.Config()
	now := time.Now()
	items := []model.Item{{Key: "a", LastHumanActivity: now}, {Key: "b", BlockedOn: "owner"}, {Key: "c", LastHumanActivity: now.AddDate(-2, 0, 0)}}
	for i := range items {
		items[i].State = model.StateOpen
		items[i].Source = "example"
		items[i].Project = "team/demo"
	}
	for _, quiet := range []bool{false, true, false} {
		for i := range items {
			items[i].Quiet = quiet
		}
		res, err := db.Sync(ctx, "example", items, now, func(model.Item) (float64, string) { return 1, "" })
		if err != nil || res.Gone != 0 {
			t.Fatal(res, err)
		}
		got, err := db.Items(ctx)
		if err != nil || len(got) != 3 || got[0].State != model.StateOpen {
			t.Fatal(got, err)
		}
		for _, v := range [][]model.Item{views.Next(c, got, now, 0, views.Filter{}), views.WaitingOn(c, got, "owner"), views.Stale(c, got, now)} {
			if (len(v) == 0) != quiet {
				t.Fatalf("quiet=%v view=%v", quiet, v)
			}
		}
		if strings.Contains(digest.Render(c, got, nil, now, digest.Options{}), "3 open items in 1 quiet repos") != quiet {
			t.Fatal("digest")
		}
	}
}
