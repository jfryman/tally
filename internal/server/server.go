// Package server is `tally serve`: a sync scheduler, the HTTP endpoints
// (/healthz, /metrics, a small read-only JSON/Markdown API) and the MCP server
// (streamable HTTP at /mcp). Everything it exposes is read-only.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/digest"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/store"
	"github.com/jfryman/tally/internal/syncer"
	"github.com/jfryman/tally/internal/views"
)

// App wires the pieces together.
type App struct {
	Cfg     *config.Config
	Store   *store.Store
	Syncer  *syncer.Syncer
	Log     *slog.Logger
	Version string
	Reg     *prometheus.Registry
	Now     func() time.Time

	viewGauge *prometheus.GaugeVec
	syncMu    sync.Mutex
}

// New builds an App with its own metrics registry.
func New(c *config.Config, st *store.Store, log *slog.Logger, version string) *App {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	a := &App{Cfg: c, Store: st, Log: log, Version: version, Reg: reg, Now: time.Now}
	a.Syncer = &syncer.Syncer{Cfg: c, Store: st, Log: log, Metrics: syncer.NewMetrics(reg)}
	a.viewGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_items", Help: "Live items per view (all, next, waiting, stale, bots)."}, []string{"view"})
	info := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_build_info", Help: "tally version."}, []string{"version"})
	info.WithLabelValues(version).Set(1)
	reg.MustRegister(a.viewGauge, info)
	return a
}

// SyncOnce runs one sync (serialised) and refreshes the view gauges.
func (a *App) SyncOnce(ctx context.Context) error {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	_, err := a.Syncer.RunOnce(ctx)
	a.refreshGauges(ctx)
	return err
}

func (a *App) refreshGauges(ctx context.Context) {
	items, err := a.Store.Items(ctx)
	if err != nil {
		return
	}
	now := a.Now()
	bots := 0
	for _, it := range items {
		if it.Bot {
			bots++
		}
	}
	a.viewGauge.WithLabelValues("all").Set(float64(len(items)))
	a.viewGauge.WithLabelValues("next").Set(float64(len(views.Next(a.Cfg, items, now, 0, views.Filter{}))))
	a.viewGauge.WithLabelValues("waiting").Set(float64(len(views.WaitingOn(a.Cfg, items, a.Cfg.Owner))))
	a.viewGauge.WithLabelValues("stale").Set(float64(len(views.Stale(a.Cfg, items, now))))
	a.viewGauge.WithLabelValues("bots").Set(float64(bots))
}

// Run syncs now and then every SyncInterval until ctx ends.
func (a *App) Run(ctx context.Context) {
	a.refreshGauges(ctx)
	t := time.NewTicker(a.Cfg.SyncInterval)
	defer t.Stop()
	for {
		if err := a.SyncOnce(ctx); err != nil && ctx.Err() == nil {
			a.Log.Warn("sync finished with errors", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Handler is the HTTP mux.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.Handle("GET /metrics", promhttp.HandlerFor(a.Reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /api/view/{view}", a.apiView)
	mux.HandleFunc("GET /api/item", a.apiItem)
	mux.HandleFunc("GET /api/digest", a.apiDigest)
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return a.MCP() },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: a.Log}))
	return mux
}

func (a *App) healthz(w http.ResponseWriter, r *http.Request) {
	v, err := a.Store.SchemaVersion(r.Context())
	if err != nil {
		http.Error(w, "db: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	runs, _ := a.Store.LastRuns(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": a.Version, "schema": v, "sources": runs})
}

// load returns the live items.
func (a *App) load(ctx context.Context) ([]model.Item, error) {
	ctx, span := otel.Tracer("github.com/jfryman/tally").Start(ctx, "tally.load")
	defer span.End()
	return a.Store.Items(ctx)
}

// View computes a named view. who is for "waiting", q for "search".
func (a *App) View(ctx context.Context, name string, n int, who, q string, f views.Filter) ([]model.Item, error) {
	items, err := a.load(ctx)
	if err != nil {
		return nil, err
	}
	now := a.Now()
	switch name {
	case "next":
		if n <= 0 {
			n = 10
		}
		return views.Next(a.Cfg, items, now, n, f), nil
	case "waiting":
		if who == "" {
			who = a.Cfg.Owner
		}
		return views.WaitingOn(a.Cfg, items, who), nil
	case "quiet":
		return views.Quiet(items), nil
	case "stale":
		out := views.Stale(a.Cfg, items, now)
		if n > 0 && len(out) > n {
			out = out[:n]
		}
		return out, nil
	case "search":
		return views.Search(items, q, n), nil
	}
	return nil, errUnknownView
}

type viewErr string

func (e viewErr) Error() string { return string(e) }

const errUnknownView = viewErr("unknown view (next, waiting, stale, quiet, search)")

func (a *App) apiView(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	n, _ := strconv.Atoi(q.Get("n"))
	f := views.Filter{AgentOnly: q.Get("agent") == "1" || q.Get("agent") == "true", Source: q.Get("source"), Kind: q.Get("kind")}
	items, err := a.View(r.Context(), r.PathValue("view"), n, q.Get("who"), q.Get("q"), f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/markdown") || q.Get("format") == "md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte(digest.List(items)))
		return
	}
	writeJSON(w, items)
}

func (a *App) apiItem(w http.ResponseWriter, r *http.Request) {
	items, err := a.load(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	it, ok := views.Lookup(items, r.URL.Query().Get("id"))
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, it)
}

func (a *App) apiDigest(w http.ResponseWriter, r *http.Request) {
	md, err := a.Digest(r.Context(), r.URL.Query().Get("who"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = w.Write([]byte(md))
}

// Digest renders the daily digest.
func (a *App) Digest(ctx context.Context, who string) (string, error) {
	items, err := a.load(ctx)
	if err != nil {
		return "", err
	}
	runs, err := a.Store.LastRuns(ctx)
	if err != nil {
		return "", err
	}
	return digest.Render(a.Cfg, items, runs, a.Now(), digest.Options{Who: who}), nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
}
