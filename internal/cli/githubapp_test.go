package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfryman/tally/internal/fakegithub"
)

type buf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buf) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buf) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 400 {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// create runs the command against a stand-in, plays the person with the
// browser, and returns the exit code and everything that was on the screen.
func create(t *testing.T, f *fakegithub.Fake, args ...string) (int, string) {
	t.Helper()
	pollEvery = 10 * time.Millisecond
	var out buf
	code := make(chan int, 1)
	go func() {
		code <- githubApp(append([]string{"create", "--owner", "acme", "--listen", "127.0.0.1:0", "--api-url", f.URL, "--github-url", "https://github.example"}, args...), &out, &out)
	}()
	var page string
	eventually(t, "a page address", func() bool {
		page = regexp.MustCompile(`http://127\.0\.0\.1:\d+/[0-9a-f]{32}/`).FindString(out.String())
		return page != "" || len(code) > 0
	})
	if page != "" {
		resp, err := http.Get(page)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		state := regexp.MustCompile(`\?state=([0-9a-f]+)`).FindSubmatch(body)
		if state == nil {
			t.Fatalf("no form: %s", body)
		}
		browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err = browser.Get(page + "created?code=goodcode&state=" + string(state[1]))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	select {
	case c := <-code:
		s := out.String()
		for _, x := range []string{strings.Split(f.PEM, "\n")[1], "PRIVATE KEY", "SECRET", "goodcode", "ghs_"} {
			if strings.Contains(s, x) {
				t.Errorf("a secret on the screen (%.10s)", x)
			}
		}
		return c, s
	case <-time.After(20 * time.Second):
		t.Fatalf("still running: %s", out.String())
	}
	return 0, ""
}

func TestCreateKeyFile(t *testing.T) {
	f, path := fakegithub.New(t), filepath.Join(t.TempDir(), "key.pem")
	code, out := create(t, f, "--key-file", path)
	if code != 0 || !strings.Contains(out, "installation 777. The first login worked") || !strings.Contains(out, `id: "4242"`) {
		t.Fatalf("%d %s", code, out)
	}
	b, err := os.ReadFile(path)
	st, _ := os.Stat(path)
	if err != nil || string(b) != f.PEM || st.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v %v", err, st.Mode())
	}
	// a second App never overwrites the first one's key; it stops before anybody clicks
	if code, out := create(t, f, "--key-file", path); code != 1 || !strings.Contains(out, "exists already") {
		t.Errorf("%d %s", code, out)
	}
}

func TestCreateCommand(t *testing.T) {
	f, dir := fakegithub.New(t), t.TempDir()
	code, out := create(t, f, "--", "sh", "-c", `n=$(ls "$0" | wc -l); cat > "$0/$n"`, dir)
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	for i, inst := range []string{"", "777"} {
		b, err := os.ReadFile(filepath.Join(dir, string(rune('0'+i))))
		var got map[string]string
		if err != nil || json.Unmarshal(b, &got) != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if got["app_id"] != "4242" || got["private_key"] != f.PEM || got["installation_id"] != inst {
			t.Errorf("run %d: app %q installation %q", i, got["app_id"], got["installation_id"])
		}
	}
	if code, _ := create(t, f, "--", "no-such-command-here"); code != 1 {
		t.Error("a missing command must stop before anybody clicks")
	}
}

// A command that fails and prints its input must not put the key on the screen.
func TestCreateCommandThatTalks(t *testing.T) {
	f := fakegithub.New(t)
	_, out := create(t, f, "--wait", "1s", "--", "sh", "-c", "cat; exit 3")
	if !strings.Contains(out, "NOT stored yet") || !strings.Contains(out, "exit status 3") || !strings.Contains(out, "not shown") {
		t.Error(out)
	}
	if got := safeOutput("permission denied\n", f.PEM); got != ": permission denied" {
		t.Errorf("%q", got)
	}
}

func TestCreateNotInstalled(t *testing.T) {
	f, path := fakegithub.New(t), filepath.Join(t.TempDir(), "key.pem")
	f.Installed = nil
	code, out := create(t, f, "--wait", "1s", "--key-file", path)
	if _, err := os.Stat(path); err != nil || code != 1 || !strings.Contains(out, "its key is stored, but it is not installed yet") {
		t.Errorf("%d %v %s", code, err, out)
	}
}

func TestCreateUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"nope"}, {"create"}, {"create", "--owner", "a"}, {"create", "--owner", "a", "--key-file", "x", "--", "cat"}, {"show"}} {
		if c := githubApp(args, io.Discard, io.Discard); c != 2 {
			t.Errorf("%v: %d", args, c)
		}
	}
	for _, args := range [][]string{{"--also-read", "administration"}, {"--name", strings.Repeat("x", 35)}, {"--public-url", "ftp://x"}} {
		if c := githubApp(append([]string{"create", "--owner", "a", "--listen", "127.0.0.1:0", "--key-file", filepath.Join(t.TempDir(), "k")}, args...), io.Discard, io.Discard); c != 1 {
			t.Errorf("%v: %d", args, c)
		}
	}
	for u, want := range map[string]bool{"http://127.0.0.1:1": false, "http://localhost:1": false, "https://x.example": false, "http://192.0.2.1:1": true, "http://host.example": true} {
		if plainHTTP(u) != want {
			t.Error(u)
		}
	}
}

func TestShow(t *testing.T) {
	f, path := fakegithub.New(t), filepath.Join(t.TempDir(), "key.pem")
	if err := writeKey(path, f.PEM); err != nil {
		t.Fatal(err)
	}
	show := func() (int, string) {
		var out bytes.Buffer
		return appShow(context.Background(), []string{"--id", "4242", "--key-file", path, "--api-url", f.URL}, &out, &out), out.String()
	}
	if code, out := show(); code != 0 || !strings.Contains(out, "installation 777 on acme: all repositories") {
		t.Errorf("%d %s", code, out)
	}
	f.Installed = append(f.Installed, fakegithub.Inst(778, "employer"))
	if code, out := show(); code != 1 || !strings.Contains(out, "reads there too") {
		t.Errorf("%d %s", code, out)
	}
	f.App["permissions"] = map[string]string{"issues": "write"}
	if code, out := show(); code != 1 || !strings.Contains(out, "more than read") {
		t.Errorf("%d %s", code, out)
	}
}
