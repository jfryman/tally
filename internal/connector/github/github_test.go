package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/fakegithub"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/testcfg"
)

func fixture(t *testing.T) searchPage {
	b, err := os.ReadFile("testdata/search.json")
	if err != nil {
		t.Fatal(err)
	}
	var p searchPage
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNormalize(t *testing.T) {
	c := testcfg.Config()
	p := fixture(t)
	pr := Normalize(c, "github", p.Items[0])
	if pr.Kind != model.KindMR || pr.Ref != "acme/tool#88" || pr.Key != "github:acme/tool#88" || pr.Project != "acme/tool" {
		t.Errorf("pr identity %+v", pr)
	}
	if pr.URL != "https://github.com/acme/tool/pull/88" {
		t.Errorf("url %q", pr.URL)
	}
	if pr.Urgency != 3 {
		t.Errorf("urgency-3 label (GitHub dash form) not read: %d", pr.Urgency)
	}
	if pr.BlockedOn != "alice" { // agent-gh's PR waits on the owner
		t.Errorf("blocked %q", pr.BlockedOn)
	}
	is := Normalize(c, "github", p.Items[1])
	if is.Kind != model.KindIssue || is.Impact != 3 || is.Size != "S" || is.BlockedOn != "" {
		t.Errorf("issue %+v", is)
	}
	if p.Items[2].User.Type != "Bot" {
		t.Fatal("missing account type")
	}
	if bot := Normalize(c, "github", p.Items[2]); !bot.Bot {
		t.Error("dependabot PR should be bot noise")
	}
}

func TestFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh" {
			http.Error(w, "no", 401)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			_, _ = w.Write([]byte(`{"archived":false,"pushed_at":"2099-01-01T00:00:00Z"}`))
			return
		}
		if r.URL.Path != "/search/issues" || !strings.Contains(r.URL.Query().Get("q"), "user:acme") {
			http.NotFound(w, r)
			return
		}
		// like GitHub with a fine-grained token: one kind per search
		q := r.URL.Query().Get("q")
		pr := strings.Contains(q, "is:pull-request")
		if pr == strings.Contains(q, "is:issue") {
			http.Error(w, "Query must include 'is:issue' or 'is:pull-request'", 422)
			return
		}
		b, _ := os.ReadFile("testdata/search.json")
		var all, out struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.Unmarshal(b, &all)
		for _, it := range all.Items {
			if (it["pull_request"] != nil) == pr {
				out.Items = append(out.Items, it)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	t.Setenv("TALLY_TEST_GH", "gh")
	c := testcfg.Config()
	s := c.Sources[1]
	s.URL = srv.URL
	g, err := New(c, s)
	if err != nil {
		t.Fatal(err)
	}
	items, err := g.Fetch(context.Background(), nil)
	if err != nil || len(items) != 3 {
		t.Fatalf("items %d err %v", len(items), err)
	}
}

func TestDisabledWithoutToken(t *testing.T) {
	c := testcfg.Config()
	_, err := New(c, c.Sources[1])
	if err == nil || !strings.Contains(err.Error(), connector.ErrDisabled.Error()) {
		t.Fatalf("want disabled, got %v", err)
	}
}

// A connector lives as long as tally does, so it must notice a new login.
func TestLoginIsReadAgain(t *testing.T) {
	want := "one"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+want {
			http.Error(w, "no", 401)
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one")
	g, err := New(testcfg.Config(), config.Source{Name: "github", Kind: "github", URL: srv.URL, Owners: []string{"acme"}, TokenFile: file})
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"one", "two", "three"} {
		want = tok
		write(tok)
		if _, err := g.Fetch(context.Background(), nil); err != nil {
			t.Fatalf("%s: %v", tok, err)
		}
	}
	write("")
	if _, err := g.Fetch(context.Background(), nil); !errors.Is(err, config.ErrNoToken) {
		t.Errorf("empty file: %v", err)
	}
}

func TestLoginAsApp(t *testing.T) {
	f := fakegithub.New(t)
	file := filepath.Join(t.TempDir(), "key.pem")
	s := config.Source{Name: "github", Kind: "github", URL: f.URL, Owners: []string{"acme", "other"}, Optional: true, App: &config.GitHubApp{ID: "4242", KeyFile: file}}
	if _, err := New(testcfg.Config(), s); !errors.Is(err, connector.ErrDisabled) {
		t.Fatalf("no key yet: %v", err)
	}
	if err := os.WriteFile(file, []byte(f.PEM), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := New(testcfg.Config(), s)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := g.Fetch(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if f.Minted != 1 {
		t.Errorf("%d tokens for two syncs", f.Minted)
	}
}
