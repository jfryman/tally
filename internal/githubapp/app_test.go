package githubapp

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jfryman/tally/internal/fakegithub"
)

func login(f *fakegithub.Fake, installation string) *App {
	a := New(f.URL, "4242", installation, func() ([]byte, error) { return []byte(f.PEM), nil })
	a.now = f.Clock
	return a
}

func TestTokenIsKeptAndRenewed(t *testing.T) {
	f, ctx := fakegithub.New(t), context.Background()
	a := login(f, "777")
	for i, step := range []struct {
		wait time.Duration
		want string
	}{{0, "ghs_fake1"}, {44 * time.Minute, "ghs_fake1"}, {2 * time.Minute, "ghs_fake2"}, {46 * time.Minute, "ghs_fake3"}, {3 * time.Hour, "ghs_fake4"}} {
		f.Add(step.wait)
		if got, err := a.Token(ctx); err != nil || got != step.want {
			t.Fatalf("step %d: %q %v, want %q", i, got, err, step.want)
		}
	}
	if !maps.Equal(f.Asked, Rights) {
		t.Errorf("asked for %v", f.Asked)
	}
}

func TestOldTokenBridgesAnOutage(t *testing.T) {
	f, ctx := fakegithub.New(t), context.Background()
	a := login(f, "777")
	_, _ = a.Token(ctx)
	f.Fail = 500
	f.Add(50 * time.Minute)
	if got, err := a.Token(ctx); err != nil || got != "ghs_fake1" {
		t.Fatalf("ten minutes left: %q %v", got, err)
	}
	f.Add(10 * time.Minute)
	if got, err := a.Token(ctx); err == nil || got != "" || !strings.Contains(err.Error(), "HTTP 500 broken") {
		t.Fatalf("dead token: %q %v", got, err)
	}
	f.Fail = 0
	if got, err := a.Token(ctx); err != nil || got != "ghs_fake2" {
		t.Fatalf("after the outage: %q %v", got, err)
	}
}

func TestInstallationIsFound(t *testing.T) {
	f, ctx := fakegithub.New(t), context.Background()
	if got, err := login(f, "").Token(ctx); err != nil || got != "ghs_fake1" {
		t.Fatalf("one installation: %q %v", got, err)
	}
	f.Installed = nil
	if _, err := login(f, "").Token(ctx); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("none: %v", err)
	}
	f.Installed = []map[string]any{fakegithub.Inst(777, "acme"), fakegithub.Inst(778, "other")}
	if _, err := login(f, "").Token(ctx); err == nil || !strings.Contains(err.Error(), "acme=777, other=778") {
		t.Errorf("two: %v", err)
	}
}

func TestKeys(t *testing.T) {
	f, ctx := fakegithub.New(t), context.Background()
	b, err := x509.MarshalPKCS8PrivateKey(f.Key)
	if err != nil {
		t.Fatal(err)
	}
	other := fakegithub.New(t)
	key, kerr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})), error(nil)
	a := New(f.URL, "4242", "777", func() ([]byte, error) { return []byte(key), kerr })
	a.now = f.Clock
	if _, err := a.Token(ctx); err != nil {
		t.Fatalf("PKCS#8: %v", err)
	}
	// a key that was replaced is used for the next token, without a new App
	f.Add(time.Hour)
	key = other.PEM
	if _, err := a.Token(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a stranger's key: %v", err)
	}
	key = f.PEM
	if got, err := a.Token(ctx); err != nil || got != "ghs_fake2" {
		t.Errorf("new key: %q %v", got, err)
	}
	f.Add(time.Hour)
	key = "not a key: SECRET"
	if _, err := a.Token(ctx); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("broken key: %v", err)
	}
	kerr = errors.New("no such file")
	if _, err := a.Token(ctx); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("no key: %v", err)
	}
}

// Whatever goes wrong, an error never holds the App's login or the one-time code.
func TestErrorsHoldNoSecret(t *testing.T) {
	f, ctx := fakegithub.New(t), context.Background()
	a := login(f, "777")
	a.id = "1"
	_, err := a.Token(ctx)
	if err == nil || strings.Contains(err.Error(), "eyJ") {
		t.Errorf("refused: %v", err)
	}
	f.Close()
	c := creator(t, f, nil)
	_, err = c.exchange(ctx, "goodcode")
	if err == nil || strings.Contains(err.Error(), "goodcode") {
		t.Errorf("unreachable: %v", err)
	}
}
