package githubapp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// More are the rights that may be added for other readers of the same App.
// Always read: there is no way to ask for write here.
var More = []string{"actions", "checks", "contents", "deployments", "discussions", "statuses"}

// Created is a new App. PrivateKey is the only copy there is: GitHub keeps
// the public half.
type Created struct {
	AppID          string `json:"app_id"`
	InstallationID string `json:"installation_id,omitempty"`
	PrivateKey     string `json:"private_key"`
	Slug           string `json:"-"`
	URL            string `json:"-"`
}

// Creator runs GitHub's manifest flow: a page with one button, GitHub's own
// page, and back here with a one-time code that is exchanged for the key.
type Creator struct {
	GitHub string // https://github.com
	API    string // https://api.github.com
	Public string // where the browser reaches this server, no trailing slash

	Owner    string // the account that must end up owning the App
	Org      bool
	Name     string
	Homepage string
	Extra    []string // of More

	// Store puts the key away. It is called again after a failure: the key
	// stays in memory until it is stored or the program ends.
	Store func(context.Context, Created) error
	Say   func(string)

	path, state string
	http        *http.Client
	done        chan struct{}

	mu     sync.Mutex
	got    *Created
	stored bool
}

// Rights returns the rights the App gets.
func (c *Creator) Rights() (map[string]string, error) {
	r := maps.Clone(Rights)
	for _, x := range c.Extra {
		if !slices.Contains(More, x) {
			return nil, fmt.Errorf("unknown right %q (known: %s; all of them read-only)", x, strings.Join(More, ", "))
		}
		r[x] = "read"
	}
	return r, nil
}

// Manifest is what GitHub is asked to create: private, read-only, no webhook.
func (c *Creator) Manifest() (string, error) {
	r, err := c.Rights()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(map[string]any{
		"name": c.Name, "url": c.Homepage, "public": false,
		"redirect_url":        c.Public + c.path + "created",
		"default_permissions": r, "default_events": []string{},
		"description": "Read-only login for " + c.Owner + "'s own tools.",
	})
	return string(b), err
}

// Init checks the input and picks the page's unguessable address.
func (c *Creator) Init() error {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`).MatchString(c.Owner) {
		return errors.New("owner: the login of the account that will own the App")
	}
	if c.Name == "" || len(c.Name) > 34 {
		return errors.New("name: 1 to 34 characters (GitHub's limit), unique on GitHub")
	}
	for _, p := range []*string{&c.GitHub, &c.API, &c.Public} {
		*p = strings.TrimRight(*p, "/")
		u, err := url.Parse(*p)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("not a web address: %q", *p)
		}
	}
	c.path, c.state = "/"+random()+"/", random()
	c.http = &http.Client{Timeout: 30 * time.Second}
	c.done = make(chan struct{})
	_, err := c.Rights()
	return err
}

// URL is the page to open. Whoever has it can only create an App; its key is
// kept only if Owner owns it.
func (c *Creator) URL() string { return c.Public + c.path }

// Done is closed when the key is stored.
func (c *Creator) Done() <-chan struct{} { return c.done }

// Result returns the App after Done.
func (c *Creator) Result() Created {
	c.mu.Lock()
	defer c.mu.Unlock()
	return *c.got
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ServeHTTP serves the page and takes GitHub's answer.
func (c *Creator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r.URL.Path {
	case c.path:
		if c.stored {
			c.page(w, http.StatusOK, view{Title: "One step left", Install: c.install()})
			return
		}
		m, err := c.Manifest()
		if err != nil {
			c.page(w, http.StatusInternalServerError, view{Title: "Something is wrong", Problem: err.Error()})
			return
		}
		rights, _ := c.Rights()
		c.page(w, http.StatusOK, view{Title: "A read-only GitHub App for " + c.Owner, Action: c.action(), Manifest: m, Rights: slices.Sorted(maps.Keys(rights))})
	case c.path + "created":
		c.created(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (c *Creator) action() string {
	p := "/settings/apps/new"
	if c.Org {
		p = "/organizations/" + c.Owner + p
	}
	return c.GitHub + p + "?state=" + c.state
}

func (c *Creator) install() string { return c.GitHub + "/apps/" + c.got.Slug + "/installations/new" }

var codeOK = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

func (c *Creator) created(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(c.state)) != 1 {
		c.page(w, http.StatusBadRequest, view{Title: "Not from this page", Problem: "GitHub's answer doesn't belong to this page. Start again.", Again: c.path})
		return
	}
	if c.got == nil {
		if !codeOK.MatchString(q.Get("code")) {
			c.page(w, http.StatusBadRequest, view{Title: "No code", Problem: "GitHub sent no code. Start again.", Again: c.path})
			return
		}
		got, err := c.exchange(context.WithoutCancel(r.Context()), q.Get("code"))
		if err != nil {
			c.Say("the App's key did not arrive: " + err.Error())
			c.page(w, http.StatusBadGateway, view{Title: "The key did not arrive", Problem: err.Error() + ". If GitHub lists the new App, delete it there and start again.", Again: c.path})
			return
		}
		c.got = got
	}
	if !c.stored {
		if err := c.Store(context.WithoutCancel(r.Context()), *c.got); err != nil {
			c.Say("the key is NOT stored yet: " + err.Error() + ". Fix that and reload the page; keep this program running, it holds the only copy")
			c.page(w, http.StatusBadGateway, view{Title: "The key is not stored yet", Problem: "Storing it failed. The program still has it: fix the cause, then reload this page."})
			return
		}
		c.stored = true
		c.Say("App " + c.got.Slug + " (id " + c.got.AppID + ") is created and its key is stored")
		close(c.done)
	}
	http.Redirect(w, r, c.install(), http.StatusSeeOther)
}

// exchange trades the code for the App. The answer also has a webhook secret
// and a client secret: tally needs neither, so they are dropped here.
func (c *Creator) exchange(ctx context.Context, code string) (*Created, error) {
	var out struct {
		ID          json.Number       `json:"id"`
		Slug        string            `json:"slug"`
		PEM         string            `json:"pem"`
		URL         string            `json:"html_url"`
		Permissions map[string]string `json:"permissions"`
		Events      []string          `json:"events"`
		Owner       struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := call(ctx, c.http, http.MethodPost, c.API+"/app-manifests/"+code+"/conversions", "", nil, &out); err != nil {
		return nil, err
	}
	want, _ := c.Rights()
	for k, v := range out.Permissions {
		if want[k] != v {
			return nil, fmt.Errorf("the App has a right nobody asked for (%.40q: %.40q): its key is thrown away", k, v)
		}
	}
	for k := range want {
		if out.Permissions[k] == "" {
			c.Say("note: GitHub did not give the App the right " + k)
		}
	}
	switch {
	case !strings.EqualFold(out.Owner.Login, c.Owner):
		return nil, fmt.Errorf("the App belongs to %.40q, not to %q: its key is thrown away", out.Owner.Login, c.Owner)
	case len(out.Events) > 0:
		return nil, errors.New("the App listens to events nobody asked for: its key is thrown away")
	case !codeOK.MatchString(out.Slug):
		return nil, errors.New("GitHub's answer has no usable App name")
	}
	if _, err := parseKey([]byte(out.PEM)); err != nil {
		return nil, err
	}
	return &Created{AppID: out.ID.String(), PrivateKey: out.PEM, Slug: out.Slug, URL: out.URL}, nil
}

type view struct {
	Title, Problem, Again, Action, Manifest, Install string
	Rights                                           []string
}

func (c *Creator) page(w io.Writer, code int, v view) {
	if rw, ok := w.(http.ResponseWriter); ok {
		rw.WriteHeader(code)
	}
	_ = page.Execute(w, v)
}

var page = template.Must(template.New("p").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>:root{color-scheme:light dark}body{font:18px/1.5 system-ui,sans-serif;max-width:34rem;margin:2rem auto;padding:0 1rem}
button,a.b{display:block;box-sizing:border-box;width:100%;padding:1rem;font:inherit;font-weight:600;text-align:center;text-decoration:none;border:0;border-radius:.6rem;background:#1f7a3a;color:#fff}
small{opacity:.8}</style>
<h1>{{.Title}}</h1>
{{if .Problem}}<p>{{.Problem}}</p>{{end}}
{{if .Again}}<a class="b" href="{{.Again}}">Start again</a>{{end}}
{{if .Install}}<p>The App exists and its key is stored. Now install it on your repositories.</p><a class="b" href="{{.Install}}">Install it</a>{{end}}
{{if .Action}}<p>It can only read: {{range $i, $r := .Rights}}{{if $i}}, {{end}}{{$r}}{{end}}. It is private and has no webhook.</p>
<ol><li>Tap the button. GitHub shows the name: tap <b>Create GitHub App</b>.</li>
<li>GitHub asks where to install it: choose the repositories, tap <b>Install</b>.</li></ol>
<form method="post" action="{{.Action}}"><input type="hidden" name="manifest" value="{{.Manifest}}"><button>Go to GitHub</button></form>
<p><small>Be signed in to GitHub in this browser first. The App's key goes from GitHub to the program that shows this page. It is never on a screen or in your downloads.</small></p>{{end}}
</html>
`))
