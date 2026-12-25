package server

import (
	"context"
	"encoding/json"
	"github.com/jfryman/tally/internal/digest"
	"github.com/jfryman/tally/internal/views"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/testcfg"
)

var now = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func app(t *testing.T) *App {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := testcfg.Config()
	a := New(c, st, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	a.Now = func() time.Time { return now }
	items := []model.Item{
		{Key: "gl:a/b#1", Source: "gl", Kind: model.KindIssue, Ref: "a/b#1", URL: "https://gl.example.com/a/b/-/issues/1", Title: "rotate key", State: "open", Impact: 3, Urgency: 3, Size: "S", LastHumanActivity: now},
		{Key: "gl:a/b!2", Source: "gl", Kind: model.KindMR, Ref: "a/b!2", URL: "https://gl.example.com/a/b/-/merge_requests/2", Title: "lode update", State: "open", BlockedOn: "alice", LastHumanActivity: now},
	}
	if _, err := st.Sync(ctx, "gl", items, now, a.Syncer.Scorer(now)); err != nil {
		t.Fatal(err)
	}
	_ = st.RecordRun(ctx, "gl", now, now, "ok", store.Result{Items: 2}, "")
	a.refreshGauges(ctx)
	return a
}

func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(app(t).Handler())
	defer srv.Close()
	get := func(p string) (int, string) {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	if c, b := get("/healthz"); c != 200 || !strings.Contains(b, `"ok":true`) {
		t.Errorf("healthz %d %s", c, b)
	}
	if c, b := get("/metrics"); c != 200 || !strings.Contains(b, `tally_items{view="waiting"} 1`) {
		t.Errorf("metrics %d", c)
	}
	if _, b := get("/api/view/next?format=md"); !strings.HasPrefix(b, "1. [a/b#1](https://gl.example.com/a/b/-/issues/1) rotate key") {
		t.Errorf("next md: %s", b)
	}
	if _, b := get("/api/digest"); !strings.Contains(b, "## Waiting on alice (1)") {
		t.Errorf("digest: %s", b)
	}
	if c, _ := get("/api/view/nope"); c != 400 {
		t.Errorf("unknown view %d", c)
	}
}

func TestMCPEndToEnd(t *testing.T) {
	srv := httptest.NewServer(app(t).Handler())
	defer srv.Close()
	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	if got := strings.Join(names, ","); got != "tally_digest,tally_item,tally_next,tally_search,tally_stale,tally_waiting_on" {
		t.Errorf("tools %s", got)
	}
	call := func(name string, args map[string]any) string {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("%s: error result %+v", name, res.Content)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if s := call("tally_next", map[string]any{"n": 10}); !strings.Contains(s, "[a/b#1](https://gl.example.com/a/b/-/issues/1)") || strings.Contains(s, "a/b!2") {
		t.Errorf("next: %s", s)
	}
	if s := call("tally_waiting_on", map[string]any{"who": "alice"}); !strings.Contains(s, "[a/b!2](https://gl.example.com/a/b/-/merge_requests/2)") {
		t.Errorf("waiting: %s", s)
	}
	if s := call("tally_item", map[string]any{"id": "a/b#1"}); !strings.Contains(s, "I3(label)×U3(label)÷E1(S)") {
		t.Errorf("item: %s", s)
	}
	if s := call("tally_search", map[string]any{"query": "lode"}); !strings.Contains(s, "a/b!2") {
		t.Errorf("search: %s", s)
	}
}

func TestSearchQuiet(t *testing.T) {
	items := views.Search([]model.Item{{Title: "needle", Quiet: true}, {Title: "other"}}, "needle", 20)
	if len(items) != 1 || !strings.Contains(digest.List(items), "quiet") {
		t.Fatalf("search text: %s", digest.List(items))
	}
	for _, result := range []any{items, out(items)} {
		data, err := json.Marshal(result)
		if err != nil || !strings.Contains(string(data), `"quiet":true`) {
			t.Fatalf("search JSON: %s (%v)", data, err)
		}
	}
}
