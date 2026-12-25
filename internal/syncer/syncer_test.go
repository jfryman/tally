package syncer

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/testcfg"
)

func TestGitHubPartialProgress(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query().Get("q"); {
		case r.URL.Path == "/repos/example/demo":
			io.WriteString(w, `{"archived":false,"pushed_at":"2099-01-01T00:00:00Z"}`)
		case strings.Contains(q, "is:issue"):
			io.WriteString(w, `{"total_count":1,"items":[{"number":2,"title":"new","repository_url":"https://api.github.com/repos/example/demo"}]}`)
		case strings.Contains(q, "is:pull-request"):
			http.Error(w, "pull request search unavailable", http.StatusServiceUnavailable)
		default:
			http.Error(w, "missing kind", http.StatusUnprocessableEntity)
		}
	}))
	defer srv.Close()
	cfg := testcfg.Config()
	src := cfg.Sources[1]
	src.URL = srv.URL
	cfg.Sources = []config.Source{src}
	t.Setenv("TALLY_TEST_GH", "gh")
	s := Syncer{Cfg: cfg, Store: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	now := time.Now()
	pr := model.Item{Key: src.Name + ":example/demo#1", Source: src.Name, Kind: model.KindMR, Ref: "example/demo#1", State: model.StateOpen}
	if _, err := db.Sync(ctx, src.Name, []model.Item{pr}, now, s.Scorer(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunOnce(ctx); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected pull request error, got %v", err)
	}
	items, err := db.Items(ctx)
	if err != nil || len(items) != 2 {
		t.Fatalf("want preserved PR plus new issue, got %v (%v)", items, err)
	}
	runs, err := db.LastRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].Status != "error" || !strings.Contains(runs[0].Error, "HTTP 503") {
		t.Fatalf("want recorded error, got %v (%v)", runs, err)
	}
}
