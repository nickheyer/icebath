package tools

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/nudges"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// ledgerFile is the SQLite database filename stored in each profile directory.
	ledgerFile    = "verification_evidence.db"
	schemaVersion = 1
	// Retention limits for verification events.
	evidenceDays     = 30
	eventsPerSession = 100
	eventsKept       = 10_000
	// changedKept is the maximum number of changed paths tracked per workspace state.
	changedKept = 200
	// unattributedKept is the maximum number of unattributed check runs cached in memory.
	unattributedKept = 256
	// verifyCommand is the canonical command recorded for verify_project runs.
	verifyCommand = Project
)

var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS verification_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at TEXT NOT NULL,
		session_id TEXT NOT NULL,
		cwd TEXT NOT NULL,
		root TEXT NOT NULL,
		command TEXT NOT NULL,
		canonical_command TEXT NOT NULL,
		kind TEXT NOT NULL,
		scope TEXT NOT NULL,
		status TEXT NOT NULL,
		exit_code INTEGER NOT NULL,
		output_summary TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS verification_state (
		session_id TEXT NOT NULL,
		root TEXT NOT NULL,
		last_event_id INTEGER,
		last_edit_at TEXT,
		changed_paths_json TEXT NOT NULL DEFAULT '[]',
		PRIMARY KEY (session_id, root)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_verification_events_session_root ON verification_events(session_id, root, id DESC)`,
}

// Ledger tracks verification checks and post-check file edits per profile, session, and workspace.
type Ledger struct {
	mu  sync.Mutex
	dbs map[string]*sql.DB
	// sessions identifies imported sessions and delivers one-time profile notices.
	sessions *sessions.Registry
	// runs identifies registered run sources.
	runs *runner.Registry
	// terminal provides per-session command environments for locating temp directories.
	terminal *terminal.Terminal
	// Most recent unattributed check per (session, root) pair.
	unattributed map[[2]string]unattributed
	seq          uint64
}

type unattributed struct {
	command, at string
	seq         uint64
}

func newLedger(stores *sessions.Registry, runs *runner.Registry, host *terminal.Terminal) *Ledger {
	return &Ledger{dbs: map[string]*sql.DB{}, sessions: stores, runs: runs, terminal: host, unattributed: map[[2]string]unattributed{}}
}

// temps returns the session's configured temp directory followed by the OS temp directory.
func (l *Ledger) temps(cfg *config.Config, session string) []string {
	var out []string
	if l.terminal != nil {
		env := l.terminal.SessionEnv(cfg, session)
		if dir := cmp.Or(env["TMPDIR"], env["TEMP"], env["TMP"]); dir != "" {
			out = append(out, dir)
		}
	}
	if dir := os.TempDir(); !slices.Contains(out, dir) {
		out = append(out, dir)
	}
	return out
}

// Event is a recorded verification event in the ledger.
type Event struct {
	ID        int64
	Created   string
	Session   string
	Cwd       string
	Root      string
	Command   string
	Canonical string
	Kind      string
	Scope     string
	Status    string
	Code      int
	Summary   string
}

// stamp formats t as a UTC timestamp string for lexicographical comparison.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000+00:00") }

func now() string { return stamp(time.Now()) }

// sessionKey normalizes empty session IDs to "default".
func sessionKey(id string) string {
	if id == "" {
		return "default"
	}
	return id
}

// Enabled reports whether verification tracking is active for cfg and platform.
func (l *Ledger) Enabled(cfg *config.Config, platform string) bool {
	if cfg == nil {
		return false
	}
	mode := cfg.GetString(verifyconfig.OnStop)
	return nudges.Checking(mode, mode != nudges.Off && l.chat(platform))
}

// Built-in non-chat surfaces that remain tracked even when their plugins are disabled.
var own = []string{"acp", "api_server", "cron", "gateway", "kanban", "msgraph_webhook", "recovered", "tool", "webhook"}

// chat reports whether surface represents an external chat platform rather than an internal or local surface.
func (l *Ledger) chat(surface string) bool {
	surface = strings.ToLower(strings.TrimSpace(surface))
	if tools.Local(surface) || slices.Contains(own, surface) {
		return false
	}
	if l.runs != nil && slices.ContainsFunc(l.runs.Sources(), func(source runner.Source) bool { return source.Name == surface }) {
		return false
	}
	if l.sessions != nil {
		if _, imported := l.sessions.Importer(surface); imported {
			return false
		}
	}
	return true
}

// db opens and initializes the profile's ledger database, quarantining damaged or incompatible files.
func (l *Ledger) db(ctx context.Context, cfg *config.Config) (*sql.DB, error) {
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), ledgerFile)
	if db, ok := l.dbs[path]; ok {
		return db, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	want, err := sqlitex.Declare(ctx, schema...)
	if err != nil {
		return nil, err
	}
	var db *sql.DB
	err = sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if locked {
			if err := l.quarantine(cfg.Profile(), path); err != nil {
				return err
			}
		}
		var err error
		db, err = openLedger(ctx, path, want)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); other && locked {
			if err := l.aside(cfg.Profile(), path, sqlitex.OtherVersion, otherVersionText); err != nil {
				return err
			}
			db, err = openLedger(ctx, path, want)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	l.dbs[path] = db
	return db, nil
}

// User notices displayed when a ledger database is quarantined.
const (
	damagedText      = "The verification ledger was empty or damaged, so icebath started a new one. The old ledger is saved at %s."
	otherVersionText = "The verification ledger was created by another icebath version, so icebath started a new one. The old " +
		"ledger is saved at %s."
)

// quarantine moves a damaged ledger database to a backup path and notifies the profile.
func (l *Ledger) quarantine(profile, path string) error {
	kind, _, err := sqlitex.Damaged(path)
	if err != nil || kind == "" {
		return err
	}
	return l.aside(profile, path, kind, damagedText)
}

// aside moves the ledger database to a backup file and notifies only the owning profile.
func (l *Ledger) aside(profile, path, kind, told string) error {
	backup, err := sqlitex.Aside(path, kind)
	if err != nil {
		return fmt.Errorf("The verification ledger at %s is unusable and could not be moved: %s", path,
			strs.Sentence(err.Error()))
	}
	l.sessions.TellIn(profile, fmt.Sprintf(told, backup))
	return nil
}

// openLedger opens the SQLite ledger and reconciles its schema, returning *sqlitex.Mismatch on incompatible layouts.
func openLedger(ctx context.Context, path string, want *sqlitex.Schema) (*sql.DB, error) {
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	if err := ready(ctx, db, want); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ready verifies the schema layout, enables WAL mode, and applies DDL in a single transaction.
func ready(ctx context.Context, db *sql.DB, want *sqlitex.Schema) error {
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := sqlitex.Reconcile(ctx, tx, want); err != nil {
		return err
	}
	for _, ddl := range schema {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO meta(key, value) VALUES ('schema_version', ?)", schemaVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// transaction runs body inside a database transaction (caller must hold l.mu).
func (l *Ledger) transaction(ctx context.Context, cfg *config.Config, body func(tx *sql.Tx) error) error {
	db, err := l.db(ctx, cfg)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := body(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// insert records a verification event, clears changed paths for the session, and updates sibling sessions on full verify passes.
func (l *Ledger) insert(ctx context.Context, cfg *config.Config, e Event) (Event, error) {
	e.Created = now()
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.unattributed, [2]string{e.Session, e.Root})
	err := l.transaction(ctx, cfg, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "INSERT INTO verification_events(created_at, session_id, cwd, root, command, canonical_command, kind, scope, "+
			"status, exit_code, output_summary) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", e.Created, e.Session, e.Cwd, e.Root, e.Command, e.Canonical,
			e.Kind, e.Scope, e.Status, e.Code, e.Summary)
		if err != nil {
			return err
		}
		if e.ID, err = res.LastInsertId(); err != nil {
			return errors.New("verification event insert did not return an id")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO verification_state(session_id, root, last_event_id, last_edit_at, changed_paths_json) "+
			"VALUES (?, ?, ?, NULL, '[]') ON CONFLICT(session_id, root) DO UPDATE SET last_event_id = excluded.last_event_id, last_edit_at = NULL, "+
			"changed_paths_json = '[]'", e.Session, e.Root, e.ID); err != nil {
			return err
		}
		if e.Kind == "verify" && e.Status == "passed" && e.Scope == "full" {
			if _, err := tx.ExecContext(ctx, "UPDATE verification_state SET last_event_id = ?, last_edit_at = NULL, changed_paths_json = '[]' "+
				"WHERE root = ? AND session_id != ?", e.ID, e.Root, e.Session); err != nil {
				return err
			}
		}
		return prune(ctx, tx, e.Session, e.Root)
	})
	return e, err
}

// prune enforces per-session, age, and global retention limits without deleting events referenced by verification_state.
func prune(ctx context.Context, tx *sql.Tx, session, root string) error {
	cutoff := stamp(time.Now().Add(-evidenceDays * 24 * time.Hour))
	for _, s := range []struct {
		query string
		args  []any
	}{
		{"DELETE FROM verification_events WHERE session_id = ? AND root = ? AND id NOT IN (SELECT id FROM verification_events WHERE " +
			"session_id = ? AND root = ? ORDER BY id DESC LIMIT ?)", []any{session, root, session, root, eventsPerSession}},
		{"DELETE FROM verification_state WHERE (last_edit_at IS NOT NULL AND last_edit_at < ?) OR (last_edit_at IS NULL AND last_event_id IN " +
			"(SELECT id FROM verification_events WHERE created_at < ?))", []any{cutoff, cutoff}},
		{"DELETE FROM verification_events WHERE created_at < ? AND id NOT IN (SELECT last_event_id FROM verification_state WHERE last_event_id " +
			"IS NOT NULL)", []any{cutoff}},
		{"DELETE FROM verification_events WHERE id NOT IN (SELECT id FROM verification_events ORDER BY id DESC LIMIT ?) AND id NOT IN " +
			"(SELECT last_event_id FROM verification_state WHERE last_event_id IS NOT NULL)", []any{eventsKept}},
	} {
		if _, err := tx.ExecContext(ctx, s.query, s.args...); err != nil {
			return err
		}
	}
	return nil
}

// workspaceOf returns the project root for dir, or dir itself if outside any project.
func workspaceOf(dir string) (string, bool) {
	project, ok := tools.ProjectOf(dir)
	if !ok {
		return fsx.Written(cmp.Or(dir, ".")), false
	}
	return project.Root, true
}

// recordRun logs a foreground check command or ad-hoc script if attributed, or caches it if its exit status was masked.
func (l *Ledger) recordRun(ctx context.Context, cfg *config.Config, run tools.Run) (*Event, error) {
	if run.Command == "" {
		return nil, nil
	}
	project, ok := tools.ProjectOf(run.Cwd)
	if !ok {
		return nil, nil
	}
	session := sessionKey(run.Session)
	var canonical, kind, scope string
	var status int
	if m := findCanonical(run.Command, project.Verify, run.Code, run.Pipeline, true); m != nil && m.known {
		canonical, status, kind, scope = m.canonical, m.status, kindOf(m.canonical), "full"
		if slices.ContainsFunc(m.trailing, target) {
			scope = "targeted"
		}
	} else {
		if len(project.Verify) == 0 && adHoc(run.Command, project.Root, run.Code, l.temps(cfg, run.Session)) {
			canonical, kind, scope, status = adHocCommand, "ad_hoc", "targeted", run.Code
		} else {
			if findCanonical(run.Command, project.Verify, run.Code, nil, false) != nil {
				l.remember(session, project.Root, run.Command)
			}
			return nil, nil
		}
	}
	result := "failed"
	if status == 0 {
		result = "passed"
	}
	e, err := l.insert(ctx, cfg, Event{Session: session, Cwd: fsx.Written(cmp.Or(run.Cwd, ".")), Root: project.Root, Command: run.Command,
		Canonical: canonical, Kind: kind, Scope: scope, Status: result, Code: run.Code, Summary: summarize(run.Output)})
	return &e, err
}

// remember caches the latest unattributed check for (session, root), evicting the oldest entry past unattributedKept.
func (l *Ledger) remember(session, root, command string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	l.unattributed[[2]string{session, root}] = unattributed{command, now(), l.seq}
	for len(l.unattributed) > unattributedKept {
		var oldest [2]string
		var seq uint64
		for key, run := range l.unattributed {
			if seq == 0 || run.seq < seq {
				oldest, seq = key, run.seq
			}
		}
		delete(l.unattributed, oldest)
	}
}

// hidden returns the latest unattributed check command if it occurred after since, or "".
func (l *Ledger) hidden(session, root, since string) string {
	l.mu.Lock()
	run, ok := l.unattributed[[2]string{sessionKey(session), root}]
	l.mu.Unlock()
	if !ok || since != "" && since >= run.at {
		return ""
	}
	return run.command
}

// Verify records a completed verify_project run for the workspace containing dir.
func (l *Ledger) Verify(ctx context.Context, cfg *config.Config, dir, session string, ok bool, scope, output string) error {
	if !l.Enabled(cfg, "") {
		return nil
	}
	root, _ := workspaceOf(dir)
	if scope != "full" && scope != "targeted" {
		scope = "full"
	}
	status, code := "failed", 1
	if ok {
		status, code = "passed", 0
	}
	_, err := l.insert(ctx, cfg, Event{Session: sessionKey(session), Cwd: fsx.Written(dir), Root: root, Command: verifyCommand,
		Canonical: verifyCommand, Kind: "verify", Scope: scope, Status: status, Code: code, Summary: summarize(output)})
	return err
}

// edited records modified file paths and marks the session's workspace verification state as stale.
func (l *Ledger) edited(ctx context.Context, cfg *config.Config, session, dir string, paths []string) error {
	if _, ok := tools.ProjectOf(dir); !ok {
		return nil
	}
	root, _ := workspaceOf(dir)
	session = sessionKey(session)
	at := now()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.transaction(ctx, cfg, func(tx *sql.Tx) error {
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT changed_paths_json FROM verification_state WHERE session_id = ? AND root = ?", session, root).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		changed := decodePaths(raw.String)
		for _, path := range paths {
			if path != "" && !slices.Contains(changed, path) {
				changed = append(changed, path)
			}
		}
		slices.Sort(changed)
		changed = changed[max(0, len(changed)-changedKept):]
		encoded, err := json.Marshal(changed)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO verification_state(session_id, root, last_event_id, last_edit_at, changed_paths_json) VALUES "+
			"(?, ?, NULL, ?, ?) ON CONFLICT(session_id, root) DO UPDATE SET last_edit_at = excluded.last_edit_at, changed_paths_json = "+
			"excluded.changed_paths_json", session, root, at, string(encoded))
		return err
	})
}

// decodePaths parses a JSON string array of changed file paths, returning an empty slice on error.
func decodePaths(raw string) []string {
	var paths []string
	if raw == "" || json.Unmarshal([]byte(raw), &paths) != nil {
		return []string{}
	}
	return paths
}

// Status summarizes a session's current verification state, changed paths, and latest event.
type Status struct {
	// "disabled", "not_applicable", "unverified", "stale", or the latest event's own status.
	State string
	// Workspace root and session key, empty until a workspace was identified.
	Root    string
	Session string
	// Paths changed since the last check, sorted.
	Changed []string
	// Latest event that counts for the workspace, nil when there is none.
	Event *Event
}

const eventColumns = "id, created_at, session_id, cwd, root, command, canonical_command, kind, scope, status, exit_code, output_summary"

func scanEvent(row *sql.Row) (*Event, error) {
	var e Event
	err := row.Scan(&e.ID, &e.Created, &e.Session, &e.Cwd, &e.Root, &e.Command, &e.Canonical, &e.Kind, &e.Scope, &e.Status, &e.Code, &e.Summary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// newestVerify returns the most recent full passing verify event for root at or after since.
func newestVerify(ctx context.Context, tx *sql.Tx, root, since string) (*Event, error) {
	query := "SELECT " + eventColumns + " FROM verification_events WHERE root = ? AND kind = 'verify' AND status = 'passed' AND scope = 'full'"
	args := []any{root}
	if since != "" {
		query += " AND created_at >= ?"
		args = append(args, since)
	}
	return scanEvent(tx.QueryRowContext(ctx, query+" ORDER BY id DESC LIMIT 1", args...))
}

// Status reports the best known verification state of the workspace containing dir as session sees it, without running anything:
// "disabled" when verification tracking is off for platform, "not_applicable" when dir is in no project, and otherwise what status
// derives. It never upgrades targeted evidence into a workspace-wide pass.
func (l *Ledger) Status(ctx context.Context, cfg *config.Config, platform, session, dir string) (Status, error) {
	if !l.Enabled(cfg, platform) {
		return Status{State: "disabled"}, nil
	}
	if _, ok := tools.ProjectOf(dir); dir == "" || !ok {
		return Status{State: "not_applicable"}, nil
	}
	return l.status(ctx, cfg, session, dir)
}

// status returns the session's workspace verification state, falling back to any newer full verify pass.
func (l *Ledger) status(ctx context.Context, cfg *config.Config, session, dir string) (Status, error) {
	root, _ := workspaceOf(dir)
	out := Status{State: "unverified", Root: root, Session: sessionKey(session), Changed: []string{}}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.transaction(ctx, cfg, func(tx *sql.Tx) error {
		var last sql.NullInt64
		var edit, changed sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT last_event_id, last_edit_at, changed_paths_json FROM verification_state WHERE session_id = ? AND root = ?",
			out.Session, root).Scan(&last, &edit, &changed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.Changed = decodePaths(changed.String)
		var e *Event
		if last.Valid {
			if e, err = scanEvent(tx.QueryRowContext(ctx, "SELECT "+eventColumns+" FROM verification_events WHERE id = ?", last.Int64)); err != nil {
				return err
			}
		}
		stale := e != nil && edit.String != "" && edit.String > e.Created
		if e == nil || stale {
			shared, err := newestVerify(ctx, tx, root, edit.String)
			if err != nil {
				return err
			}
			if shared != nil {
				e, stale = shared, false
			}
		}
		if e == nil {
			return nil
		}
		out.Event, out.State = e, e.Status
		if stale {
			out.State = "stale"
		}
		return nil
	})
	return out, err
}

// Close closes all open profile ledger databases.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var errs []error
	for path, db := range l.dbs {
		errs = append(errs, db.Close())
		delete(l.dbs, path)
	}
	return errors.Join(errs...)
}
