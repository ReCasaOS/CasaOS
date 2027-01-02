package widgethistory

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/glebarez/go-sqlite"
)

var (
	widgetPattern = regexp.MustCompile(`^[a-z0-9]{8}$`)
	fieldPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

const schema = `
CREATE TABLE policy (
	widget_id TEXT PRIMARY KEY, source_tag TEXT NOT NULL, revision INTEGER NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('off','active','paused','pending')),
	interval_s INTEGER NOT NULL CHECK(interval_s BETWEEN 60 AND 3600),
	retention_days INTEGER NOT NULL CHECK(retention_days IN (1,7))
);
CREATE TABLE series (
	sid INTEGER PRIMARY KEY, public_id TEXT NOT NULL UNIQUE,
	widget_id TEXT NOT NULL REFERENCES policy(widget_id) ON DELETE CASCADE,
	field_ref TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('gauge','counter')),
	unit TEXT NOT NULL, closed_ms INTEGER
);
CREATE UNIQUE INDEX open_field ON series(widget_id,field_ref) WHERE closed_ms IS NULL;
CREATE TABLE sample (
	sid INTEGER NOT NULL REFERENCES series(sid) ON DELETE CASCADE,
	at_ms INTEGER NOT NULL, value REAL, quality TEXT NOT NULL,
	segment INTEGER NOT NULL, interval_s INTEGER NOT NULL,
	CHECK(quality IN ('ok','missing','error')),
	CHECK((quality='ok') = (value IS NOT NULL)),
	PRIMARY KEY(sid,at_ms)
) WITHOUT ROWID;
CREATE TABLE metadata (name TEXT PRIMARY KEY,value TEXT NOT NULL);
PRAGMA user_version=1;`

// Store serializes transactional policy changes, observation buffering and reads.
// Callers must supply the keyed source binding after validating the saved widget.
type Store struct {
	mu          sync.Mutex
	db          *sql.DB
	dir         string
	pending     []sample
	health      map[string]string
	clockAnchor time.Time
}

type sample struct {
	sid      int64
	at       int64
	value    *float64
	quality  string
	segment  int64
	interval int
}

// Open is called only if the feature is already in use or the owner activates it.
func Open(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := EnsureDirectory(dir); err != nil {
		return nil, ErrUnavailable
	}
	path := filepath.Join(dir, "history.sqlite")
	for _, file := range []string{path, path + "-journal"} {
		info, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || !ownedFile(info) {
			return nil, ErrUnavailable
		}
		if err := os.Chmod(file, 0600); err != nil {
			return nil, ErrUnavailable
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		err = f.Close()
	} else if errors.Is(err, os.ErrExist) {
		err = nil
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	// SQLite accepts URI query parameters. Encode the checked filesystem path
	// so a configured directory containing ? or # cannot change driver options.
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := (&url.URL{Scheme: "file", Path: uriPath}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, ErrUnavailable
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	store := &Store{db: db, dir: dir, health: map[string]string{}, clockAnchor: time.Now()}
	if err = store.initialize(); err != nil {
		db.Close()
		return nil, fmt.Errorf("%w: initialize", ErrUnavailable)
	}
	return store, nil
}

// EnsureDirectory checks the store and its parent directories before callers
// create binding keys or open SQLite. The parent is the stats directory.
func EnsureDirectory(dir string) error {
	parent := filepath.Dir(dir)
	root := filepath.Dir(parent)
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || !ownedFile(info) || !safeDirectory(info) {
		return ErrUnavailable
	}
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	info, err = os.Lstat(parent)
	if err != nil || !info.IsDir() || !ownedFile(info) || !safeDirectory(info) {
		return ErrUnavailable
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err = os.Lstat(dir)
	if err != nil || !info.IsDir() || !ownedFile(info) || !safeDirectory(info) {
		return ErrUnavailable
	}
	return os.Chmod(dir, 0700)
}

func (s *Store) initialize() error {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != 0 && version != 1 {
		return ErrUnavailable
	}
	for _, pragma := range []string{
		"PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=250", "PRAGMA page_size=4096",
		"PRAGMA journal_mode=DELETE", "PRAGMA synchronous=FULL", "PRAGMA cache_size=-2048",
		"PRAGMA temp_store=MEMORY", "PRAGMA max_page_count=8192",
	} {
		if _, err := s.db.Exec(pragma); err != nil {
			return err
		}
	}
	var pages, pageSize int
	if err := s.db.QueryRow("PRAGMA max_page_count").Scan(&pages); err != nil {
		return err
	}
	if err := s.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	if pages > 8192 || pageSize != 4096 {
		return ErrUnavailable
	}
	if version == 0 {
		return s.transaction(func(tx *sql.Tx) error { _, err := tx.Exec(schema); return err })
	}
	return nil
}

func (s *Store) transaction(run func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) BindEpoch(epoch string) error {
	if epoch == "" || len(epoch) > 128 {
		return ErrBinding
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.transaction(func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRow("SELECT value FROM metadata WHERE name='restore_epoch'").Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current == epoch {
			return nil
		}
		if _, err = tx.Exec("DELETE FROM policy"); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR REPLACE INTO metadata(name,value) VALUES('restore_epoch',?)", epoch); err != nil {
			return err
		}
		s.pending = nil
		clear(s.health)
		return nil
	})
	return err
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(s.flush(), s.db.Close())
}

func EmptyConfig(widgetID string) Config {
	return Config{WidgetID: widgetID, State: "off", IntervalSec: 300, RetentionDays: 7, Series: []Series{}, Health: "waiting"}
}

func (s *Store) config(widgetID string) (Config, error) {
	c := EmptyConfig(widgetID)
	err := s.db.QueryRow("SELECT source_tag,revision,state,interval_s,retention_days FROM policy WHERE widget_id=?", widgetID).
		Scan(&c.SourceTag, &c.Revision, &c.State, &c.IntervalSec, &c.RetentionDays)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	rows, err := s.db.Query("SELECT sid,public_id,field_ref,kind,unit,closed_ms IS NOT NULL FROM series WHERE widget_id=? ORDER BY sid", widgetID)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var series Series
		if err = rows.Scan(&series.sid, &series.ID, &series.FieldRef, &series.Kind, &series.Unit, &series.Closed); err != nil {
			rows.Close()
			return c, err
		}
		c.Series = append(c.Series, series)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return c, err
	}
	rows.Close()
	var last sql.NullInt64
	// Each (sid,at_ms) index supports a reverse seek to the newest sample.
	// MAX over all samples of an IN-list would repeatedly scan the week's data.
	for _, series := range c.Series {
		if series.Closed {
			continue
		}
		var ts int64
		err = s.db.QueryRow("SELECT at_ms FROM sample WHERE sid=? ORDER BY at_ms DESC LIMIT 1", series.sid).Scan(&ts)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return c, err
		}
		if err == nil && (!last.Valid || ts > last.Int64) {
			last = sql.NullInt64{Int64: ts, Valid: true}
		}
	}
	for _, p := range s.pending {
		for _, series := range c.Series {
			if p.sid == series.sid && !series.Closed && (!last.Valid || p.at > last.Int64) {
				last = sql.NullInt64{Int64: p.at, Valid: true}
			}
		}
	}
	if last.Valid {
		c.LastAt = time.UnixMilli(last.Int64)
		c.Health = "ok"
	}
	if state := s.health[widgetID]; state != "" {
		c.Health = state
	}
	if c.State == "pending" {
		c.Health = "blocked"
	}
	return c, nil
}

func (s *Store) Config(widgetID, sourceTag string) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err == nil && c.State != "off" && c.SourceTag != sourceTag {
		return c, ErrBinding
	}
	return c, err
}

func (s *Store) Policies() ([]Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query("SELECT widget_id FROM policy WHERE state='active' ORDER BY widget_id")
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	configs := make([]Config, 0, len(ids))
	for _, id := range ids {
		c, err := s.config(id)
		if err != nil {
			return nil, err
		}
		configs = append(configs, c)
	}
	return configs, nil
}

func (s *Store) Remaining() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM series").Scan(&count)
	return max(0, MaxSeries-count), err
}

func validInput(in PolicyInput) bool {
	if (in.State != "active" && in.State != "paused") || in.IntervalSec < 60 || in.IntervalSec > 3600 || (in.RetentionDays != 1 && in.RetentionDays != 7) || len(in.Selection) < 1 || len(in.Selection) > MaxPerWidget {
		return false
	}
	seen := map[string]bool{}
	for _, sel := range in.Selection {
		if !fieldPattern.MatchString(sel.FieldRef) || seen[sel.FieldRef] || (sel.Kind != "gauge" && sel.Kind != "counter") || len(sel.Unit) > 48 {
			return false
		}
		seen[sel.FieldRef] = true
	}
	return true
}

func newID() (string, error) {
	var b [16]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}

func (s *Store) Configure(widgetID, sourceTag string, expectedRevision int64, in PolicyInput, now time.Time) (Config, error) {
	if !widgetPattern.MatchString(widgetID) || sourceTag == "" || len(sourceTag) > 128 || !validInput(in) {
		return Config{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return c, err
	}
	if c.Revision != expectedRevision {
		return c, ErrStale
	}
	if c.State == "pending" || c.State != "off" && c.SourceTag != sourceTag {
		return c, ErrBinding
	}
	if in.State == "active" && !storageAvailable(s.dir) {
		return c, ErrUnavailable
	}
	// Flush before changing interval or retention so observations keep their original generation.
	// A user must also be able to pause collection when a buffered write fails.
	flushErr := s.flush()
	if flushErr != nil && in.State == "active" {
		return c, flushErr
	}
	err = s.transaction(func(tx *sql.Tx) error {
		keep := map[int64]bool{}
		var incoming []Selection
		for _, sel := range in.Selection {
			found := false
			for _, series := range c.Series {
				if !series.Closed && series.FieldRef == sel.FieldRef && series.Kind == sel.Kind && series.Unit == sel.Unit {
					keep[series.sid] = true
					found = true
					break
				}
			}
			if !found {
				incoming = append(incoming, sel)
			}
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM series").Scan(&count); err != nil {
			return err
		}
		if count+len(incoming) > MaxSeries {
			return ErrQuota
		}
		if _, err := tx.Exec(`INSERT INTO policy(widget_id,source_tag,revision,state,interval_s,retention_days) VALUES(?,?,?,?,?,?)
ON CONFLICT(widget_id) DO UPDATE SET source_tag=excluded.source_tag, revision=excluded.revision,state=excluded.state,interval_s=excluded.interval_s,retention_days=excluded.retention_days`, widgetID, sourceTag, c.Revision+1, in.State, in.IntervalSec, in.RetentionDays); err != nil {
			return err
		}
		for _, series := range c.Series {
			if !series.Closed && !keep[series.sid] {
				if _, err := tx.Exec("UPDATE series SET closed_ms=? WHERE sid=?", now.UnixMilli(), series.sid); err != nil {
					return err
				}
			}
		}
		for _, sel := range incoming {
			id, err := newID()
			if err != nil {
				return err
			}
			if _, err = tx.Exec("INSERT INTO series(public_id,widget_id,field_ref,kind,unit) VALUES(?,?,?,?,?)", id, widgetID, sel.FieldRef, sel.Kind, sel.Unit); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return c, err
	}
	if flushErr != nil {
		s.discard(c)
	}
	delete(s.health, widgetID)
	return s.config(widgetID)
}

func (s *Store) discard(c Config) {
	ids := map[int64]bool{}
	for _, series := range c.Series {
		ids[series.sid] = true
	}
	kept := s.pending[:0]
	for _, p := range s.pending {
		if !ids[p.sid] {
			kept = append(kept, p)
		}
	}
	clear(s.pending[len(kept):])
	s.pending = kept
	delete(s.health, c.WidgetID)
}

// Invalidate persists a stop before a recipe or secret can be replaced.
func (s *Store) Invalidate(widgetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return err
	}
	if c.State == "off" || c.State == "pending" {
		return nil
	}
	// Preserve already accepted samples through cosmetic edits. If the disk
	// cannot accept the batch, stopping the old policy takes precedence.
	_ = s.flush()
	if _, err = s.db.Exec("UPDATE policy SET state='pending',revision=revision+1 WHERE widget_id=?", widgetID); err != nil {
		return err
	}
	s.discard(c)
	return nil
}

// Reconcile completes an invalidation. An unchanged source retains compatible fields.
// A changed source loses all previous series and requires another explicit activation.
func (s *Store) Reconcile(widgetID, oldTag, newTag string, fields []string, resume bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return err
	}
	if c.State == "off" {
		return nil
	}
	if c.State != "pending" || c.SourceTag != oldTag {
		return ErrBinding
	}
	valid := map[string]bool{}
	for _, field := range fields {
		valid[field] = true
	}
	return s.transaction(func(tx *sql.Tx) error {
		var state string
		if oldTag != newTag {
			if _, err := tx.Exec("DELETE FROM series WHERE widget_id=?", widgetID); err != nil {
				return err
			}
			state = "off"
		} else {
			state = "paused"
			active := 0
			for _, series := range c.Series {
				if series.Closed {
					continue
				}
				if !valid[series.FieldRef] {
					if _, err := tx.Exec("UPDATE series SET closed_ms=? WHERE sid=?", time.Now().UnixMilli(), series.sid); err != nil {
						return err
					}
				} else {
					active++
				}
			}
			if resume && active > 0 {
				state = "active"
			}
		}
		_, err := tx.Exec("UPDATE policy SET source_tag=?, state=?, revision=revision+1 WHERE widget_id=?", newTag, state, widgetID)
		return err
	})
}

// Delete removes a widget's series and retains its revision so repeated clears are safe.
func (s *Store) Delete(widgetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return err
	}
	if c.State == "off" && len(c.Series) == 0 {
		return nil
	}
	err = s.transaction(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM series WHERE widget_id=?", widgetID); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE policy SET state='off',revision=revision+1 WHERE widget_id=?", widgetID)
		return err
	})
	if err == nil {
		s.discard(c)
	}
	return err
}

// Forget is used when the widget itself is deleted, so stale policy entries
// cannot accumulate as widgets are created and removed.
func (s *Store) Forget(widgetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return err
	}
	if _, err = s.db.Exec("DELETE FROM policy WHERE widget_id=?", widgetID); err != nil {
		return err
	}
	s.discard(c)
	return nil
}
