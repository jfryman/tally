// Package cli is tally's command line: serve, sync, the read views, digest,
// backup/check. Read views run against the local database, or against a
// running server with --server (its read-only HTTP API).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/digest"
	"github.com/jfryman/tally/internal/server"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/telemetry"
	"github.com/jfryman/tally/internal/views"
)

const usage = `tally: one list of open work across trackers and plan files (read-only).

Usage: tally [--config FILE] [--server URL] <command> [args]

  serve                 sync on a schedule; serve /healthz /metrics /api/* and MCP at /mcp
  sync                  sync every source once and print counts per source
  next [-n 10] [-agent] [-source S] [-kind K]
                        top items by score (unblocked, not stale, no bots)
  waiting [WHO]         items waiting on WHO (default: config owner)
  quiet                 open items omitted for repository inactivity
  stale [-n 25]         no human activity for stale_days, oldest first
  search WORDS...       items matching every word
  show ID               one item (key, ref or URL) with its score explanation
  digest [-who WHO]     Markdown digest: top 10, waiting, stale, bots, sources
  backup OUT.db         consistent copy of the database (VACUUM INTO) + integrity check
  check FILE.db         integrity check + item count of a database copy
  github-app create     make a private, read-only GitHub App and put its key away
  github-app show       an App's rights and where it is installed
  version

Config: --config or $TALLY_CONFIG (default tally.yaml). Server: --server or $TALLY_SERVER.
`

// Main runs the CLI and returns the exit code.
func Main(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tally", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", envOr("TALLY_CONFIG", "tally.yaml"), "config file")
	srv := fs.String("server", os.Getenv("TALLY_SERVER"), "read views from a running tally (http://host:port)")
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}
	cmd, cargs := rest[0], rest[1:]
	if cmd == "version" {
		fmt.Fprintln(stdout, "tally", version)
		return 0
	}
	if cmd == "help" || cmd == "-h" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if cmd == "check" {
		return check(cargs, stdout, stderr)
	}
	if cmd == "github-app" {
		return githubApp(cargs, stdout, stderr)
	}
	if *srv != "" && isRead(cmd) {
		return remote(*srv, cmd, cargs, stdout, stderr)
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(stderr, "tally:", err)
		return 1
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.DB)
	if err != nil {
		fmt.Fprintln(stderr, "tally: open db:", err)
		return 1
	}
	defer st.Close()
	app := server.New(cfg, st, log, version)

	switch cmd {
	case "serve":
		return serve(ctx, app, log, version)
	case "sync":
		res, err := app.Syncer.RunOnce(ctx)
		for _, r := range res {
			fmt.Fprintf(stdout, "%-14s items=%d added=%d changed=%d gone=%d\n", r.Source, r.Items, r.Added, r.Changed, r.Gone)
		}
		if err != nil {
			fmt.Fprintln(stderr, "tally: sync:", err)
			return 1
		}
		return 0
	case "backup":
		if len(cargs) != 1 {
			fmt.Fprintln(stderr, "usage: tally backup OUT.db")
			return 2
		}
		if err := st.Backup(ctx, cargs[0]); err != nil {
			fmt.Fprintln(stderr, "tally: backup:", err)
			return 1
		}
		info, _ := os.Stat(cargs[0])
		fmt.Fprintf(stdout, "backup %s: %d bytes, integrity ok\n", cargs[0], info.Size())
		return 0
	}
	return local(ctx, app, cmd, cargs, stdout, stderr)
}

func isRead(cmd string) bool {
	switch cmd {
	case "next", "waiting", "stale", "quiet", "search", "show", "digest":
		return true
	}
	return false
}

type viewArgs struct {
	n                    int
	agent                bool
	source, kind, who, q string
	id                   string
}

func parseView(cmd string, args []string, stderr io.Writer) (viewArgs, bool) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var v viewArgs
	def := 0
	switch cmd {
	case "next":
		def = 10
	case "stale":
		def = 25
	case "search":
		def = 20
	}
	fs.IntVar(&v.n, "n", def, "how many")
	fs.BoolVar(&v.agent, "agent", false, "only agent-ok items")
	fs.StringVar(&v.source, "source", "", "only this source")
	fs.StringVar(&v.kind, "kind", "", "only this kind")
	fs.StringVar(&v.who, "who", "", "person")
	if err := fs.Parse(args); err != nil {
		return v, false
	}
	switch cmd {
	case "waiting":
		if fs.NArg() > 0 {
			v.who = fs.Arg(0)
		}
	case "search":
		v.q = strings.Join(fs.Args(), " ")
	case "show":
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "usage: tally show ID")
			return v, false
		}
		v.id = fs.Arg(0)
	}
	return v, true
}

func local(ctx context.Context, app *server.App, cmd string, args []string, stdout, stderr io.Writer) int {
	v, ok := parseView(cmd, args, stderr)
	if !ok {
		return 2
	}
	switch cmd {
	case "digest":
		md, err := app.Digest(ctx, v.who)
		if err != nil {
			fmt.Fprintln(stderr, "tally:", err)
			return 1
		}
		fmt.Fprint(stdout, md)
		return 0
	case "show":
		items, err := app.Store.Items(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "tally:", err)
			return 1
		}
		it, ok := views.Lookup(items, v.id)
		if !ok {
			fmt.Fprintf(stderr, "tally: no open item %q\n", v.id)
			return 1
		}
		fmt.Fprint(stdout, digest.Show(it))
		return 0
	case "next", "waiting", "stale", "quiet", "search":
		items, err := app.View(ctx, cmd, v.n, v.who, v.q, views.Filter{AgentOnly: v.agent, Source: v.source, Kind: v.kind})
		if err != nil {
			fmt.Fprintln(stderr, "tally:", err)
			return 1
		}
		fmt.Fprint(stdout, digest.List(items))
		return 0
	}
	fmt.Fprintf(stderr, "tally: unknown command %q\n", cmd)
	fmt.Fprint(stderr, usage)
	return 2
}

func remote(base, cmd string, args []string, stdout, stderr io.Writer) int {
	v, ok := parseView(cmd, args, stderr)
	if !ok {
		return 2
	}
	base = strings.TrimRight(base, "/")
	q := url.Values{}
	var u string
	switch cmd {
	case "digest":
		q.Set("who", v.who)
		u = base + "/api/digest?" + q.Encode()
	case "show":
		q.Set("id", v.id)
		u = base + "/api/item?" + q.Encode()
	default:
		q.Set("format", "md")
		q.Set("n", strconv.Itoa(v.n))
		q.Set("who", v.who)
		q.Set("q", v.q)
		q.Set("source", v.source)
		q.Set("kind", v.kind)
		if v.agent {
			q.Set("agent", "1")
		}
		u = base + "/api/view/" + cmd + "?" + q.Encode()
	}
	cl := &http.Client{Timeout: 20 * time.Second}
	resp, err := cl.Get(u)
	if err != nil {
		fmt.Fprintln(stderr, "tally:", err)
		return 1
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		fmt.Fprintf(stderr, "tally: %s: %s", resp.Status, b)
		return 1
	}
	_, _ = stdout.Write(b)
	return 0
}

func serve(ctx context.Context, app *server.App, log *slog.Logger, version string) int {
	shutdown, err := telemetry.Setup(ctx, version)
	if err != nil {
		log.Warn("telemetry disabled", "err", err.Error())
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(c)
	}()
	hs := &http.Server{Addr: app.Cfg.Listen, Handler: app.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go app.Run(ctx)
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(c)
	}()
	log.Info("tally serving", "addr", app.Cfg.Listen, "version", version, "sources", len(app.Cfg.Sources), "interval", app.Cfg.SyncInterval.String())
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("http", "err", err.Error())
		return 1
	}
	return 0
}

func check(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: tally check FILE.db")
		return 2
	}
	ctx := context.Background()
	if err := store.Check(ctx, args[0]); err != nil {
		fmt.Fprintln(stderr, "tally: check:", err)
		return 1
	}
	st, err := store.Open(ctx, args[0])
	if err != nil {
		fmt.Fprintln(stderr, "tally: open:", err)
		return 1
	}
	defer st.Close()
	items, err := st.Items(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "tally:", err)
		return 1
	}
	v, _ := st.SchemaVersion(ctx)
	fmt.Fprintf(stdout, "%s: integrity ok, schema %d, %d live items\n", args[0], v, len(items))
	for _, c := range views.CountBySource(items) {
		fmt.Fprintf(stdout, "  %-14s items=%d bots=%d\n", c.Source, c.Items, c.Bots)
	}
	return 0
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
