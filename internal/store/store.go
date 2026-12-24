// Package store keeps tally's state in SQLite (WAL): items, links,
// annotations, an append-only event log and sync runs. Sync is idempotent:
// items are upserted by key with a content hash; an item missing from its
// source is marked gone, never deleted.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, CGO-free static binary

	"github.com/jfryman/tally/internal/model"
)

// Store is an open database.
type Store struct {
	DB *sql.DB
}

// Open opens (creating if needed) the database at path and migrates it.
func Open(ctx context.Context, path string) (*Store, error) {
	dsn := path
	if path == ":memory:" {
		dsn = "file::memory:?cache=shared"
	} else {
		dsn = "file:" + path
	}
	dsn += sep(dsn) + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; reads are fast at this size
	s := &Store{DB: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func sep(dsn string) string {
	if strings.Contains(dsn, "?") {
		return "&"
	}
	return "?"
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// migrations are applied in order; never edit one that shipped, add a new one.
var migrations = []string{
	// 1: base schema
	`CREATE TABLE items (
		key TEXT PRIMARY KEY,
		source TEXT NOT NULL,
		kind TEXT NOT NULL,
		project TEXT NOT NULL DEFAULT '',
		ref TEXT NOT NULL,
		url TEXT NOT NULL,
		title TEXT NOT NULL,
		state TEXT NOT NULL,
		blocked_on TEXT NOT NULL DEFAULT '',
		bot INTEGER NOT NULL DEFAULT 0,
		score REAL NOT NULL DEFAULT 0,
		score_explain TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL,
		data TEXT NOT NULL,
		first_seen TEXT NOT NULL,
		changed_at TEXT NOT NULL,
		gone_at TEXT
	);
	CREATE INDEX items_source ON items(source, gone_at);
	CREATE INDEX items_ref ON items(ref);
	CREATE TABLE links (
		from_key TEXT NOT NULL,
		to_ref TEXT NOT NULL,
		kind TEXT NOT NULL,
		origin TEXT NOT NULL,
		PRIMARY KEY (from_key, to_ref, kind)
	);
	CREATE TABLE annotations (
		key TEXT NOT NULL,
		field TEXT NOT NULL,
		value TEXT NOT NULL,
		author TEXT NOT NULL,
		at TEXT NOT NULL,
		PRIMARY KEY (key, field)
	);
	CREATE TABLE events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		at TEXT NOT NULL,
		kind TEXT NOT NULL,
		key TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE sync_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source TEXT NOT NULL,
		started TEXT NOT NULL,
		finished TEXT NOT NULL,
		status TEXT NOT NULL,
		items INTEGER NOT NULL DEFAULT 0,
		added INTEGER NOT NULL DEFAULT 0,
		changed INTEGER NOT NULL DEFAULT 0,
		gone INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX sync_runs_source ON sync_runs(source, id);`,
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return err
	}
	var have int
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&have); err != nil {
		return err
	}
	for v := have + 1; v <= len(migrations); v++ {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v-1]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?)`, v, ts(time.Now())); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion returns the applied migration version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v)
	return v, err
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Result summarises one source's sync.
type Result struct {
	Source  string `json:"source"`
	Items   int    `json:"items"`
	Added   int    `json:"added"`
	Changed int    `json:"changed"`
	Gone    int    `json:"gone"`
}

// Scorer computes an item's score + explanation at a time.
type Scorer func(model.Item) (float64, string)

// Prev returns key -> (updated, last human) for a source's live items.
func (s *Store) Prev(ctx context.Context, source string) (map[string][2]time.Time, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT key, data FROM items WHERE source = ? AND gone_at IS NULL`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]time.Time{}
	for rows.Next() {
		var k, d string
		if err := rows.Scan(&k, &d); err != nil {
			return nil, err
		}
		var it model.Item
		if json.Unmarshal([]byte(d), &it) == nil {
			out[k] = [2]time.Time{it.Updated, it.LastHumanActivity}
		}
	}
	return out, rows.Err()
}

// Sync replaces one source's open set with items, at time now. Unchanged
// items (same hash) are not written, so two syncs of the same data leave the
// items, links and events tables identical.
func (s *Store) Sync(ctx context.Context, source string, items []model.Item, now time.Time, score Scorer) (Result, error) {
	return s.sync(ctx, source, items, now, score, true)
}

// SyncPartial upserts successfully fetched items without marking missing ones gone.
func (s *Store) SyncPartial(ctx context.Context, source string, items []model.Item, now time.Time, score Scorer) (Result, error) {
	return s.sync(ctx, source, items, now, score, false)
}

func (s *Store) sync(ctx context.Context, source string, items []model.Item, now time.Time, score Scorer, complete bool) (Result, error) {
	res := Result{Source: source, Items: len(items)}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	existing := map[string]struct {
		hash string
		gone bool
	}{}
	rows, err := tx.QueryContext(ctx, `SELECT key, hash, gone_at IS NOT NULL FROM items WHERE source = ?`, source)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var k, h string
		var g bool
		if err := rows.Scan(&k, &h, &g); err != nil {
			rows.Close()
			return res, err
		}
		existing[k] = struct {
			hash string
			gone bool
		}{h, g}
	}
	rows.Close()

	seen := map[string]bool{}
	for _, it := range items {
		if seen[it.Key] {
			continue // a source may list an item twice across pages
		}
		seen[it.Key] = true
		h := it.Hash()
		sc, ex := score(it)
		it.Score, it.ScoreExplain = sc, ex
		data, _ := json.Marshal(it)
		prev, ok := existing[it.Key]
		switch {
		case !ok:
			res.Added++
			if _, err := tx.ExecContext(ctx, `INSERT INTO items (key, source, kind, project, ref, url, title, state, blocked_on, bot, score, score_explain, hash, data, first_seen, changed_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				it.Key, source, it.Kind, it.Project, it.Ref, it.URL, it.Title, it.State, it.BlockedOn, it.Bot, sc, ex, h, string(data), ts(now), ts(now)); err != nil {
				return res, err
			}
			if err := event(ctx, tx, now, "added", it.Key, it.Title); err != nil {
				return res, err
			}
		case prev.hash != h || prev.gone:
			res.Changed++
			if _, err := tx.ExecContext(ctx, `UPDATE items SET kind=?, project=?, ref=?, url=?, title=?, state=?, blocked_on=?, bot=?, score=?, score_explain=?, hash=?, data=?, changed_at=?, gone_at=NULL WHERE key=?`,
				it.Kind, it.Project, it.Ref, it.URL, it.Title, it.State, it.BlockedOn, it.Bot, sc, ex, h, string(data), ts(now), it.Key); err != nil {
				return res, err
			}
			kind := "changed"
			if prev.gone {
				kind = "back"
			}
			if err := event(ctx, tx, now, kind, it.Key, ""); err != nil {
				return res, err
			}
		default:
			// Unchanged content: only the time-dependent score may move.
			if _, err := tx.ExecContext(ctx, `UPDATE items SET score=?, score_explain=?, data=? WHERE key=? AND (score<>? OR score_explain<>?)`,
				sc, ex, string(data), it.Key, sc, ex); err != nil {
				return res, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE from_key = ? AND origin = 'ref-parse'`, it.Key); err != nil {
			return res, err
		}
		for _, r := range it.Refs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO links (from_key, to_ref, kind, origin) VALUES (?,?,?,?)`, it.Key, r, "mentions", "ref-parse"); err != nil {
				return res, err
			}
		}
	}
	for k, e := range existing {
		if !complete || seen[k] || e.gone {
			continue
		}
		res.Gone++
		if _, err := tx.ExecContext(ctx, `UPDATE items SET gone_at = ? WHERE key = ?`, ts(now), k); err != nil {
			return res, err
		}
		if err := event(ctx, tx, now, "gone", k, ""); err != nil {
			return res, err
		}
	}
	return res, tx.Commit()
}

// Rescore recomputes every live item's score (due dates move urgency daily).
func (s *Store) Rescore(ctx context.Context, score Scorer) error {
	items, err := s.Items(ctx)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, it := range items {
		sc, ex := score(it)
		if sc == it.Score && ex == it.ScoreExplain {
			continue
		}
		it.Score, it.ScoreExplain = sc, ex
		data, _ := json.Marshal(it)
		if _, err := tx.ExecContext(ctx, `UPDATE items SET score=?, score_explain=?, data=? WHERE key=?`, sc, ex, string(data), it.Key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func event(ctx context.Context, tx *sql.Tx, now time.Time, kind, key, detail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO events (at, kind, key, detail) VALUES (?,?,?,?)`, ts(now), kind, key, detail)
	return err
}

// RecordRun logs one source sync attempt.
func (s *Store) RecordRun(ctx context.Context, source string, started, finished time.Time, status string, r Result, errMsg string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO sync_runs (source, started, finished, status, items, added, changed, gone, error) VALUES (?,?,?,?,?,?,?,?,?)`,
		source, ts(started), ts(finished), status, r.Items, r.Added, r.Changed, r.Gone, errMsg)
	return err
}

// Run is the last sync of a source.
type Run struct {
	Source   string    `json:"source"`
	Finished time.Time `json:"finished"`
	Status   string    `json:"status"` // ok | error | disabled
	Items    int       `json:"items"`
	Error    string    `json:"error,omitempty"`
	LastOK   time.Time `json:"last_ok"`
}

// LastRuns returns the newest run per source, with its last successful time.
func (s *Store) LastRuns(ctx context.Context) ([]Run, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.source, r.finished, r.status, r.items, r.error,
		COALESCE((SELECT MAX(finished) FROM sync_runs o WHERE o.source = r.source AND o.status = 'ok'), '')
		FROM sync_runs r WHERE r.id = (SELECT MAX(id) FROM sync_runs x WHERE x.source = r.source) ORDER BY r.source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var fin, ok string
		if err := rows.Scan(&r.Source, &fin, &r.Status, &r.Items, &r.Error, &ok); err != nil {
			return nil, err
		}
		r.Finished, _ = time.Parse(time.RFC3339, fin)
		r.LastOK, _ = time.Parse(time.RFC3339, ok)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Items returns every live (not gone) item, with annotations applied.
func (s *Store) Items(ctx context.Context) ([]model.Item, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT data, first_seen FROM items WHERE gone_at IS NULL ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Item
	for rows.Next() {
		var d, fs string
		if err := rows.Scan(&d, &fs); err != nil {
			return nil, err
		}
		var it model.Item
		if err := json.Unmarshal([]byte(d), &it); err != nil {
			return nil, err
		}
		it.FirstSeen, _ = time.Parse(time.RFC3339, fs)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Backup writes a consistent copy of the database to path (VACUUM INTO) and
// checks the copy's integrity. path must not exist.
func (s *Store) Backup(ctx context.Context, path string) error {
	if _, err := s.DB.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	return Check(ctx, path)
}

// Check opens a database file read-only and runs integrity_check.
func Check(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("integrity_check: %s", res)
	}
	return nil
}
