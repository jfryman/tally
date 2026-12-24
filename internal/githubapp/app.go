// Package githubapp signs in to GitHub as a GitHub App: it makes and renews
// the hour-long installation tokens, and creates an App by GitHub's manifest
// flow without showing the private key.
package githubapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Rights is what tally needs, and all it asks for: a token never has more,
// also when the App has.
var Rights = map[string]string{"metadata": "read", "issues": "read", "pull_requests": "read"}

// renewBefore is how long before its end a token is replaced. GitHub's tokens
// live an hour, so a sync that starts now can finish with the token it has.
const renewBefore = 15 * time.Minute

// App is a login as one installation of a GitHub App.
type App struct {
	api, id, installation string
	key                   func() ([]byte, error)
	http                  *http.Client
	now                   func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// New returns a login for App id at the API base. installation may be empty
// when the App is installed exactly once. key is called for every new token.
func New(api, id, installation string, key func() ([]byte, error)) *App {
	return &App{api: strings.TrimRight(api, "/"), id: id, installation: installation, key: key,
		http: &http.Client{Timeout: 30 * time.Second}, now: time.Now}
}

// Token returns a token that is still good for a while; it makes a new one
// when the last one nears its end. If that fails, the last one is used for as
// long as it lives.
func (a *App) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	left := a.expires.Sub(a.now())
	if a.token != "" && left > renewBefore {
		return a.token, nil
	}
	tok, exp, err := a.renew(ctx)
	if err != nil {
		if a.token != "" && left > time.Minute {
			return a.token, nil
		}
		return "", fmt.Errorf("github app: %w", err)
	}
	a.token, a.expires = tok, exp
	return tok, nil
}

func (a *App) renew(ctx context.Context) (string, time.Time, error) {
	inst := a.installation
	if inst == "" {
		all, err := a.Installations(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		switch len(all) {
		case 0:
			return "", time.Time{}, errors.New("the App is not installed on any account yet")
		case 1:
			inst = all[0].ID.String()
		default:
			var on []string
			for _, i := range all {
				on = append(on, i.Account.Login+"="+i.ID.String())
			}
			return "", time.Time{}, fmt.Errorf("the App is installed %d times, set installation_id to one of: %s", len(all), strings.Join(on, ", "))
		}
	}
	var out struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	err := a.do(ctx, http.MethodPost, "/app/installations/"+url.PathEscape(inst)+"/access_tokens", map[string]any{"permissions": Rights}, &out)
	if err != nil {
		return "", time.Time{}, err
	}
	if out.Token == "" || out.Expires.IsZero() {
		return "", time.Time{}, errors.New("GitHub's answer holds no token")
	}
	return out.Token, out.Expires, nil
}

// Installation is one account the App is installed on.
type Installation struct {
	ID      json.Number `json:"id"`
	Account struct {
		Login string `json:"login"`
	} `json:"account"`
	Selection   string            `json:"repository_selection"` // all | selected
	Permissions map[string]string `json:"permissions"`
	SuspendedAt *time.Time        `json:"suspended_at"`
}

// Installations lists where the App is installed (up to 100).
func (a *App) Installations(ctx context.Context) ([]Installation, error) {
	var out []Installation
	return out, a.do(ctx, http.MethodGet, "/app/installations?per_page=100", nil, &out)
}

// Info is the App as GitHub knows it.
type Info struct {
	Slug        string            `json:"slug"`
	URL         string            `json:"html_url"`
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
	Owner       struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Info asks GitHub about the App itself.
func (a *App) Info(ctx context.Context) (Info, error) {
	var out Info
	return out, a.do(ctx, http.MethodGet, "/app", nil, &out)
}

func (a *App) do(ctx context.Context, method, path string, body, out any) error {
	pemKey, err := a.key()
	if err != nil {
		return fmt.Errorf("private key: %w", err)
	}
	jwt, err := sign(a.id, pemKey, a.now())
	if err != nil {
		return err
	}
	return call(ctx, a.http, method, a.api+path, jwt, body, out)
}

// call makes one API request. Errors hold path, status and GitHub's own
// message, never a header or another part of the answer.
func call(ctx context.Context, hc *http.Client, method, u, bearer string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return errors.New("bad API address")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "tally")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	what := method + " " + apiPath(req.URL.Path)
	resp, err := hc.Do(req)
	if err != nil {
		var ue *url.Error // its text holds the address, and that can hold a code
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("%s: HTTP %d %.200s", what, resp.StatusCode, e.Message)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: the answer is not the expected JSON", what)
	}
	return nil
}

// apiPath hides the one-time code of the manifest flow.
func apiPath(p string) string {
	if i := strings.Index(p, "/app-manifests/"); i >= 0 {
		return p[:i] + "/app-manifests/***/conversions"
	}
	return p
}

// sign makes the App's own short login (a JWT, RS256). GitHub allows ten
// minutes at most; a minute back covers a clock that runs ahead.
func sign(id string, pemKey []byte, now time.Time) (string, error) {
	key, err := parseKey(pemKey)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	iss, _ := json.Marshal(id)
	msg := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(
		`{"iat":`+strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)+`,"exp":`+strconv.FormatInt(now.Add(8*time.Minute).Unix(), 10)+`,"iss":`+string(iss)+`}`))
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("private key: can't sign with it")
	}
	return msg + "." + enc.EncodeToString(sig), nil
}

func parseKey(b []byte) (*rsa.PrivateKey, error) {
	bad := errors.New("private key: not an RSA key in PEM form")
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, bad
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, bad
	}
	if r, ok := k.(*rsa.PrivateKey); ok {
		return r, nil
	}
	return nil, bad
}
