package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jfryman/tally/internal/fakegithub"
)

func creator(t *testing.T, f *fakegithub.Fake, store func(Created) error) *Creator {
	t.Helper()
	c := &Creator{GitHub: "https://github.example", API: f.URL, Public: "http://127.0.0.1:1/", Owner: "acme", Name: "tally-acme", Homepage: "https://tally.example",
		Say: func(s string) { noSecret(t, f, "said", s) }, Store: func(_ context.Context, a Created) error { return store(a) }}
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	return c
}

func noSecret(t *testing.T, f *fakegithub.Fake, where, s string) {
	t.Helper()
	for _, x := range []string{strings.Split(f.PEM, "\n")[1], "PRIVATE KEY", "CLIENT-SECRET", "HOOK-SECRET", "goodcode"} {
		if strings.Contains(s, x) {
			t.Errorf("%s holds a secret (%.12s)", where, x)
		}
	}
}

func visit(t *testing.T, f *fakegithub.Fake, c *Creator, path string) (int, string, string) {
	t.Helper()
	w := httptest.NewRecorder()
	c.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	b, _ := io.ReadAll(w.Body)
	noSecret(t, f, "page", string(b)+w.Header().Get("Location"))
	return w.Code, string(b), w.Header().Get("Location")
}

func TestManifestIsPrivateAndReadOnly(t *testing.T) {
	f := fakegithub.New(t)
	c := creator(t, f, nil)
	c.Extra = []string{"actions", "statuses"}
	_, body, _ := visit(t, f, c, c.path)
	m := regexp.MustCompile(`name="manifest" value="([^"]*)"`).FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `action="https://github.example/settings/apps/new?state=`+c.state+`"`) {
		t.Fatalf("no form in %s", body)
	}
	var got struct {
		Public   *bool
		Hook     any               `json:"hook_attributes"`
		Redirect string            `json:"redirect_url"`
		Rights   map[string]string `json:"default_permissions"`
		Events   []string          `json:"default_events"`
	}
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &got); err != nil {
		t.Fatal(err)
	}
	if got.Public == nil || *got.Public || got.Hook != nil || len(got.Events) != 0 {
		t.Errorf("must be private, without webhook and events: %+v", got)
	}
	if got.Redirect != "http://127.0.0.1:1"+c.path+"created" {
		t.Errorf("redirect %q", got.Redirect)
	}
	if len(got.Rights) != 5 {
		t.Errorf("rights %v", got.Rights)
	}
	for k, v := range got.Rights {
		if v != "read" {
			t.Errorf("%s=%s", k, v)
		}
	}
	c.Extra = []string{"actions=write"}
	if _, err := c.Manifest(); err == nil {
		t.Error("a right to write got through")
	}
	c.Extra, c.Org = nil, true
	if _, body, _ := visit(t, f, c, c.path); !strings.Contains(body, `action="https://github.example/organizations/acme/settings/apps/new?state=`) {
		t.Error("organization form")
	}
}

func TestCreate(t *testing.T) {
	f := fakegithub.New(t)
	var stored []Created
	broken := true
	c := creator(t, f, func(a Created) error {
		if broken {
			return errors.New("store is down")
		}
		stored = append(stored, a)
		return nil
	})
	back := c.path + "created?state=" + c.state + "&code="
	for path, want := range map[string]int{"/": 404, "/x/created?code=goodcode": 404, c.path + "created?code=goodcode": 400,
		c.path + "created?code=goodcode&state=x": 400, back: 400, back + "..%2F..%2Fapp": 400, back + "badcode": 502} {
		if code, _, _ := visit(t, f, c, path); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	if code, body, _ := visit(t, f, c, back+"goodcode"); code != 502 || !strings.Contains(body, "not stored yet") {
		t.Fatalf("broken store: %d %s", code, body)
	}
	select {
	case <-c.Done():
		t.Fatal("done without a stored key")
	default:
	}
	broken = false
	// the reload stores the key that is still in memory; a third load changes nothing
	for range 2 {
		if code, _, to := visit(t, f, c, back+"goodcode"); code != 303 || to != "https://github.example/apps/tally-acme/installations/new" {
			t.Fatalf("%d %q", code, to)
		}
	}
	<-c.Done()
	if len(stored) != 1 || stored[0].AppID != "4242" || stored[0].PrivateKey != f.PEM {
		t.Errorf("stored %d times", len(stored))
	}
	if code, body, _ := visit(t, f, c, c.path); code != 200 || !strings.Contains(body, "Install it") || strings.Contains(body, "<form") {
		t.Errorf("start page afterwards: %d %s", code, body)
	}
}

func TestWrongAppIsThrownAway(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"another owner": func(a map[string]any) { a["owner"] = map[string]string{"login": "mallory"} },
		"may write":     func(a map[string]any) { a["permissions"] = map[string]string{"issues": "write"} },
		"more rights":   func(a map[string]any) { a["permissions"] = map[string]string{"contents": "read"} },
		"events":        func(a map[string]any) { a["events"] = []string{"push"} },
		"odd name":      func(a map[string]any) { a["slug"] = "../settings" },
		"no key":        func(a map[string]any) { a["pem"] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := fakegithub.New(t)
			change(f.App)
			c := creator(t, f, func(Created) error { t.Error("stored"); return nil })
			if code, _, _ := visit(t, f, c, c.path+"created?code=goodcode&state="+c.state); code != 502 {
				t.Errorf("status %d", code)
			}
		})
	}
}
