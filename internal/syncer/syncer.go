// Package syncer runs every configured connector once and stores the result.
// One failing source never stops the others, and never marks its items gone.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/connector/github"
	"github.com/jfryman/tally/internal/connector/gitlab"
	"github.com/jfryman/tally/internal/connector/markdown"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/score"
	"github.com/jfryman/tally/internal/store"
)

// Source is the connector contract.
type Source interface {
	Name() string
	Fetch(ctx context.Context, prev map[string]connector.Prev) ([]model.Item, error)
}

// Build makes a connector for s.
func Build(c *config.Config, s config.Source) (Source, error) {
	switch s.Kind {
	case "gitlab":
		return gitlab.New(c, s)
	case "github":
		return github.New(c, s)
	case "markdown":
		return markdown.New(c, s)
	}
	return nil, fmt.Errorf("unknown kind %q", s.Kind)
}

// Metrics are the sync series (nil-safe: a Syncer without metrics skips them).
type Metrics struct {
	LastSuccess *prometheus.GaugeVec
	LastStatus  *prometheus.GaugeVec
	Items       *prometheus.GaugeVec
	Duration    *prometheus.GaugeVec
	Failures    *prometheus.CounterVec
	Enabled     *prometheus.GaugeVec
}

// NewMetrics registers the sync metrics on r.
func NewMetrics(r prometheus.Registerer) *Metrics {
	m := &Metrics{
		LastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_sync_last_success_timestamp_seconds", Help: "Unix time of the last successful sync per source."}, []string{"source"}),
		LastStatus:  prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_sync_last_status", Help: "1 if the last sync of the source succeeded, 0 if it failed."}, []string{"source"}),
		Items:       prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_source_items", Help: "Open items from the source at the last successful sync."}, []string{"source"}),
		Duration:    prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_sync_duration_seconds", Help: "Duration of the last sync per source."}, []string{"source"}),
		Failures:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tally_sync_failures_total", Help: "Failed syncs per source."}, []string{"source"}),
		Enabled:     prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tally_source_enabled", Help: "1 if the source is configured and has its credentials, 0 if disabled."}, []string{"source"}),
	}
	r.MustRegister(m.LastSuccess, m.LastStatus, m.Items, m.Duration, m.Failures, m.Enabled)
	return m
}

// Syncer runs the configured sources against a store.
type Syncer struct {
	Cfg     *config.Config
	Store   *store.Store
	Log     *slog.Logger
	Metrics *Metrics
	Now     func() time.Time

	built map[string]Source // connectors keep caches between runs
}

// Scorer returns the store scorer at now.
func (s *Syncer) Scorer(now time.Time) store.Scorer {
	return func(it model.Item) (float64, string) {
		r := score.Score(s.Cfg, it, now)
		return r.Score, r.Explain
	}
}

// RunOnce syncs every source; it returns the joined errors of failed sources.
func (s *Syncer) RunOnce(ctx context.Context) ([]store.Result, error) {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.built == nil {
		s.built = map[string]Source{}
	}
	ctx, span := otel.Tracer("github.com/jfryman/tally").Start(ctx, "tally.sync")
	defer span.End()
	var results []store.Result
	var errs []error
	for _, src := range s.Cfg.Sources {
		r, err := s.one(ctx, src)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", src.Name, err))
			continue
		}
		if r != nil {
			results = append(results, *r)
		}
	}
	if err := s.Store.Rescore(ctx, s.Scorer(s.Now())); err != nil {
		errs = append(errs, fmt.Errorf("rescore: %w", err))
	}
	err := errors.Join(errs...)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return results, err
}

func (s *Syncer) one(ctx context.Context, src config.Source) (*store.Result, error) {
	ctx, span := otel.Tracer("github.com/jfryman/tally").Start(ctx, "tally.sync.source", trace(src))
	defer span.End()
	started := s.Now()
	conn, ok := s.built[src.Name]
	if !ok {
		c, err := Build(s.Cfg, src)
		if err != nil {
			if errors.Is(err, connector.ErrDisabled) {
				s.Log.Info("source disabled", "source", src.Name, "reason", err.Error())
				s.gauge(s.Metrics.enabled(), src.Name, 0)
				_ = s.Store.RecordRun(ctx, src.Name, started, s.Now(), "disabled", store.Result{}, err.Error())
				return nil, nil
			}
			return nil, s.fail(ctx, src.Name, started, err)
		}
		conn = c
		s.built[src.Name] = c
	}
	s.gauge(s.Metrics.enabled(), src.Name, 1)
	prevRaw, err := s.Store.Prev(ctx, src.Name)
	if err != nil {
		return nil, s.fail(ctx, src.Name, started, err)
	}
	prev := make(map[string]connector.Prev, len(prevRaw))
	for k, v := range prevRaw {
		prev[k] = connector.Prev{Updated: v[0], LastHuman: v[1]}
	}
	items, err := conn.Fetch(ctx, prev)
	if err != nil {
		var partial *connector.PartialFetchError
		if len(items) > 0 && errors.As(err, &partial) {
			now := s.Now()
			if _, saveErr := s.Store.SyncPartial(ctx, src.Name, items, now, s.Scorer(now)); saveErr != nil {
				err = errors.Join(err, fmt.Errorf("store partial snapshot: %w", saveErr))
			}
		}
		span.SetStatus(codes.Error, err.Error())
		return nil, s.fail(ctx, src.Name, started, err)
	}
	now := s.Now()
	res, err := s.Store.Sync(ctx, src.Name, items, now, s.Scorer(now))
	if err != nil {
		return nil, s.fail(ctx, src.Name, started, err)
	}
	fin := s.Now()
	_ = s.Store.RecordRun(ctx, src.Name, started, fin, "ok", res, "")
	span.SetAttributes(attribute.Int("tally.items", res.Items), attribute.Int("tally.added", res.Added), attribute.Int("tally.changed", res.Changed), attribute.Int("tally.gone", res.Gone))
	s.Log.Info("sync ok", "source", src.Name, "items", res.Items, "added", res.Added, "changed", res.Changed, "gone", res.Gone, "duration", fin.Sub(started).Round(time.Millisecond).String())
	if m := s.Metrics; m != nil {
		m.LastSuccess.WithLabelValues(src.Name).Set(float64(fin.Unix()))
		m.LastStatus.WithLabelValues(src.Name).Set(1)
		m.Items.WithLabelValues(src.Name).Set(float64(res.Items))
		m.Duration.WithLabelValues(src.Name).Set(fin.Sub(started).Seconds())
	}
	return &res, nil
}

func (s *Syncer) fail(ctx context.Context, name string, started time.Time, err error) error {
	s.Log.Error("sync failed", "source", name, "err", err.Error())
	_ = s.Store.RecordRun(ctx, name, started, s.Now(), "error", store.Result{}, err.Error())
	if m := s.Metrics; m != nil {
		m.LastStatus.WithLabelValues(name).Set(0)
		m.Failures.WithLabelValues(name).Inc()
		m.Duration.WithLabelValues(name).Set(s.Now().Sub(started).Seconds())
	}
	return err
}

func (m *Metrics) enabled() *prometheus.GaugeVec {
	if m == nil {
		return nil
	}
	return m.Enabled
}

func (s *Syncer) gauge(g *prometheus.GaugeVec, label string, v float64) {
	if g != nil {
		g.WithLabelValues(label).Set(v)
	}
}

func trace(src config.Source) oteltrace.SpanStartOption {
	return oteltrace.WithAttributes(attribute.String("tally.source", src.Name), attribute.String("tally.kind", src.Kind))
}
