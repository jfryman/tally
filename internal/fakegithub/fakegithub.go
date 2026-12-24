// Package fakegithub is a stand-in for GitHub's App API, for unit tests: it
// checks the App's signature and hands out numbered tokens.
package fakegithub

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fake is the stand-in. Its App has id 4242 and installation 777.
type Fake struct {
	*httptest.Server
	Key       *rsa.PrivateKey
	PEM       string
	mu        sync.Mutex
	now       time.Time
	Minted    int
	Asked     map[string]string // rights of the last token
	Fail      int               // status for new tokens, 0 = work
	Installed []map[string]any
	App       map[string]any // answer to the code "goodcode"
}

// New starts a stand-in; it stops with the test.
func New(t *testing.T) *Fake {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &Fake{Key: k, now: time.Now(), Installed: []map[string]any{Inst(777, "acme")}}
	f.PEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	f.App = map[string]any{"id": 4242, "slug": "tally-acme", "pem": f.PEM, "html_url": "https://github.example/apps/tally-acme",
		"client_secret": "CLIENT-SECRET", "webhook_secret": "HOOK-SECRET", "owner": map[string]string{"login": "Acme"},
		"permissions": map[string]string{"metadata": "read", "issues": "read", "pull_requests": "read"}, "events": []string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// Inst is one installation.
func Inst(id int, login string) map[string]any {
	return map[string]any{"id": id, "account": map[string]string{"login": login}, "repository_selection": "all",
		"permissions": map[string]string{"issues": "read"}}
}

// Clock is the stand-in's time.
func (f *Fake) Clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Add moves its time.
func (f *Fake) Add(d time.Duration) { f.mu.Lock(); f.now = f.now.Add(d); f.mu.Unlock() }

func (f *Fake) signed(r *http.Request) error {
	p := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(p) != 3 {
		return fmt.Errorf("no JWT")
	}
	sig, _ := base64.RawURLEncoding.DecodeString(p[2])
	sum := sha256.Sum256([]byte(p[0] + "." + p[1]))
	if err := rsa.VerifyPKCS1v15(&f.Key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		return err
	}
	var c struct {
		Iss      string
		Iat, Exp int64
	}
	b, _ := base64.RawURLEncoding.DecodeString(p[1])
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	now := f.now.Unix()
	if c.Iss != "4242" || c.Iat > now || c.Exp <= now || c.Exp > now+600 {
		return fmt.Errorf("claims %+v", c)
	}
	return nil
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	if r.Method+r.URL.Path == "POST/app-manifests/goodcode/conversions" {
		answer(201, f.App)
		return
	}
	if r.URL.Path == "/search/issues" {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer ghs_fake%d", f.Minted) {
			answer(401, map[string]string{"message": "Bad credentials"})
			return
		}
		if q := r.URL.Query().Get("q"); !strings.Contains(q, "is:issue") && !strings.Contains(q, "is:pull-request") {
			answer(422, map[string]string{"message": "Query must include 'is:issue' or 'is:pull-request'"})
			return
		}
		answer(200, map[string]any{"total_count": 0, "items": []any{}})
		return
	}
	if err := f.signed(r); err != nil {
		answer(401, map[string]string{"message": "A JSON web token could not be decoded", "debug": r.Header.Get("Authorization")})
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /app":
		answer(200, f.App)
	case "GET /app/installations":
		answer(200, f.Installed)
	case "POST /app/installations/777/access_tokens":
		if f.Fail != 0 {
			answer(f.Fail, map[string]string{"message": "broken"})
			return
		}
		var in struct{ Permissions map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.Minted, f.Asked = f.Minted+1, in.Permissions
		answer(201, map[string]any{"token": fmt.Sprintf("ghs_fake%d", f.Minted), "expires_at": f.now.Add(time.Hour).UTC().Format(time.RFC3339)})
	default:
		answer(404, map[string]string{"message": "Not Found"})
	}
}
