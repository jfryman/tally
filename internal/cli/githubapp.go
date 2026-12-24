package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jfryman/tally/internal/githubapp"
)

const appUsage = `Usage:
  tally github-app create --owner LOGIN [--org] (--key-file FILE | -- COMMAND [ARGS...])
  tally github-app show --id APP_ID --key-file FILE

create serves a page with one button. GitHub makes the App (private, read-only,
no webhook) and the key goes to FILE (mode 0600, must not exist yet) or to
COMMAND's input, never to the screen. COMMAND gets JSON:
{"app_id": "...", "private_key": "..."}, and once the App is installed it runs a
second time with "installation_id" added. For example:
  tally github-app create --owner sam-gh -- bao kv put secret/tally/github-app -
Guide: docs/github-app.md

`

func githubApp(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		switch args[0] {
		case "create":
			return appCreate(ctx, args[1:], stdout, stderr)
		case "show":
			return appShow(ctx, args[1:], stdout, stderr)
		}
	}
	fmt.Fprint(stderr, appUsage)
	return 2
}

func appFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("github-app "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, appUsage); fs.PrintDefaults() }
	return fs
}

func appCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := appFlags("create", stderr)
	c := &githubapp.Creator{}
	fs.StringVar(&c.Owner, "owner", "", "account that will own the App (yours, or an organization with --org)")
	fs.BoolVar(&c.Org, "org", false, "the owner is an organization")
	fs.StringVar(&c.Name, "name", "", "the App's name, unique on GitHub, 34 characters at most (default tally-OWNER)")
	fs.StringVar(&c.Homepage, "homepage", "https://github.com/jfryman/tally", "the link shown on the App's page")
	extra := fs.String("also-read", "", "more read-only rights, for other readers of this App: "+strings.Join(githubapp.More, ","))
	keyFile := fs.String("key-file", "", "write the private key to this new file")
	listen := fs.String("listen", "127.0.0.1:8765", "address of the page")
	fs.StringVar(&c.Public, "public-url", "", "where your browser reaches that address (default http://LISTEN)")
	fs.StringVar(&c.GitHub, "github-url", "https://github.com", "GitHub (Enterprise Server: https://HOST)")
	fs.StringVar(&c.API, "api-url", "https://api.github.com", "its API (Enterprise Server: https://HOST/api/v3)")
	wait := fs.Duration("wait", time.Hour, "give up after this long")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	command := fs.Args()
	if c.Owner == "" || (*keyFile == "") == (len(command) == 0) {
		fs.Usage()
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "tally: github-app:", err)
		return 1
	}
	if c.Name == "" {
		c.Name = "tally-" + c.Owner
	}
	if *extra != "" {
		c.Extra = strings.Split(*extra, ",")
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fail(err)
	}
	defer ln.Close()
	if c.Public == "" {
		c.Public = "http://" + ln.Addr().String()
	}
	if err := c.Init(); err != nil {
		return fail(err)
	}
	c.Say = func(s string) { fmt.Fprintln(stderr, "tally: github-app:", s) }
	if *keyFile != "" {
		if err := canCreate(*keyFile); err != nil {
			return fail(err)
		}
		c.Store = func(_ context.Context, a githubapp.Created) error { return writeKey(*keyFile, a.PrivateKey) }
	} else {
		if _, err := exec.LookPath(command[0]); err != nil {
			return fail(err)
		}
		c.Store = func(ctx context.Context, a githubapp.Created) error { return feed(ctx, command, a) }
	}
	if plainHTTP(c.Public) {
		c.Say("the page is plain http on a network: somebody listening there could take GitHub's one-time code before this program does. Use https or a tunnel if you don't trust that network")
	}

	srv := &http.Server{Handler: c, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	fmt.Fprintf(stdout, "Open this in a browser that is signed in to GitHub:\n\n  %s\n\n", c.URL())

	ctx, cancel := context.WithTimeout(ctx, *wait)
	defer cancel()
	select {
	case <-ctx.Done():
		return fail(errors.New("stopped before the App was created"))
	case <-c.Done():
	}

	a := c.Result()
	app := githubapp.New(c.API, a.AppID, "", func() ([]byte, error) { return []byte(a.PrivateKey), nil })
	fmt.Fprintf(stdout, "App %s, id %s. Waiting until it is installed (%s/installations/new)\n", a.Slug, a.AppID, a.URL)
	inst, err := waitInstalled(ctx, app)
	if err != nil {
		return fail(fmt.Errorf("the App exists and its key is stored, but it is not installed yet: %w. Install it any time; tally finds the installation by itself", err))
	}
	a.InstallationID = inst.ID.String()
	if len(command) > 0 {
		if err := c.Store(ctx, a); err != nil {
			return fail(fmt.Errorf("installed (installation %s), but storing that number failed: %w", a.InstallationID, err))
		}
	}
	if _, err := app.Token(ctx); err != nil {
		return fail(fmt.Errorf("installed, but the first login failed: %w", err))
	}
	fmt.Fprintf(stdout, "Installed on %s (%s repositories), installation %s. The first login worked.\n", inst.Account.Login, inst.Selection, a.InstallationID)
	fmt.Fprintf(stdout, "\nIn tally's config, in the github source, instead of token_file:\n\n    app:\n      id: %q\n      key_file: %s\n", a.AppID, orDefault(*keyFile, "FILE   # where the stored key is mounted"))
	return 0
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// pollEvery is how often the App is asked whether it is installed.
var pollEvery = 5 * time.Second

func waitInstalled(ctx context.Context, app *githubapp.App) (githubapp.Installation, error) {
	var last error
	for {
		all, err := app.Installations(ctx)
		if err == nil && len(all) > 0 {
			return all[0], nil
		}
		if err != nil && ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			if last == nil {
				last = errors.New("gave up waiting")
			}
			return githubapp.Installation{}, last
		case <-time.After(pollEvery):
		}
	}
}

func plainHTTP(public string) bool {
	u, err := url.Parse(public)
	if err != nil || u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())
}

func canCreate(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s exists already: name a new file", path)
	}
	st, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", filepath.Dir(path))
	}
	return nil
}

func writeKey(path, key string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(key)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		_ = os.Remove(path) // half a key; the whole one is still in memory
	}
	return err
}

// feed runs command with the App as JSON on its input. Its output is not
// shown when a part of the key is in it.
func feed(ctx context.Context, command []string, a githubapp.Created) error {
	in, err := json.Marshal(a)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = bytes.NewReader(in)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w%s", filepath.Base(command[0]), err, safeOutput(string(out), a.PrivateKey))
}

func safeOutput(out, key string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	// Finds any 24 characters in a row out of a line of the key.
	for _, line := range strings.Split(key, "\n") {
		for i := 0; i+16 <= len(line); i += 8 {
			if strings.Contains(out, line[i:i+16]) {
				return " (its output holds a part of the key, so it is not shown)"
			}
		}
	}
	if len(out) > 400 {
		out = out[:400] + "..."
	}
	return ": " + out
}

func appShow(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := appFlags("show", stderr)
	id := fs.String("id", "", "App ID")
	keyFile := fs.String("key-file", "", "private key (/dev/stdin works)")
	api := fs.String("api-url", "https://api.github.com", "GitHub's API")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" || *keyFile == "" {
		fs.Usage()
		return 2
	}
	key, err := os.ReadFile(*keyFile)
	if err != nil {
		fmt.Fprintln(stderr, "tally: github-app:", err)
		return 1
	}
	app := githubapp.New(*api, *id, "", func() ([]byte, error) { return key, nil })
	info, err := app.Info(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "tally: github-app:", err)
		return 1
	}
	all, err := app.Installations(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "tally: github-app:", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s  %s  owner %s\nrights: %s\n", info.Slug, info.URL, info.Owner.Login, rights(info.Permissions))
	for _, i := range all {
		note := ""
		if i.SuspendedAt != nil {
			note = "  SUSPENDED"
		}
		fmt.Fprintf(stdout, "installation %s on %s: %s repositories, %s%s\n", i.ID, i.Account.Login, i.Selection, rights(i.Permissions), note)
	}
	if len(all) == 0 {
		fmt.Fprintln(stdout, "not installed anywhere")
	}
	code := 0
	for _, v := range info.Permissions {
		if v != "read" {
			fmt.Fprintln(stdout, "WARNING: this App can do more than read. tally only asks for read tokens, but the key can make others")
			code = 1
			break
		}
	}
	for _, i := range all {
		if !strings.EqualFold(i.Account.Login, info.Owner.Login) {
			fmt.Fprintln(stdout, "WARNING: installed on an account that isn't its owner's: whoever holds this key reads there too")
			code = 1
			break
		}
	}
	return code
}

func rights(m map[string]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, " ")
}
