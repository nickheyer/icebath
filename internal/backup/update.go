package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Taken summarizes what was backed up before an update; problems are non-fatal so updates still proceed.
type Taken struct {
	Snapshot  string
	Archive   string
	Emergency []string
	Problems  []string
}

// updateWait bounds how long a pre-update backup waits on an active backup lock.
const updateWait = time.Minute

const (
	// emergencyInfix marks pre-update emergency database copies next to the live file.
	emergencyInfix = ".pre-update-emergency-"
	// damagedInfix marks backup copies saved from damaged databases before repair.
	damagedInfix = ".damaged-"
	// emergencyKept is the number of newest emergency or damaged copies retained per database.
	emergencyKept = 2
	// abandonedStaging is the age after which incomplete emergency .partial files are cleaned up.
	abandonedStaging = 2 * time.Hour
)

// BeforeUpdate creates the configured pre-update snapshot and/or local full archive (always including
// secrets), warns on damaged databases, and creates emergency copies for any State/Secret databases
// missed by both backups. Status lines are sent to say if non-nil.
func (b *Backup) BeforeUpdate(ctx context.Context, mode string, say func(line string)) Taken {
	if say == nil {
		say = func(string) {}
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = b.config.GetString(backupconfig.BeforeUpdate)
	}
	var taken Taken
	if mode == backupconfig.Off {
		say("Pre-update backup is disabled.")
		return taken
	}
	problem := func(text string) {
		taken.Problems = append(taken.Problems, text)
		say(text)
	}
	say("Taking snapshot of all profiles...")
	err := b.exclusive(ctx, updateWait, func() error {
		id, err := b.snapshot(ctx, "before update", ByUpdate, Scope{Shared: true})
		taken.Snapshot = id
		return err
	})
	// Track database member names successfully backed up by snapshot or full archive.
	held := map[string]bool{}
	switch {
	case err != nil:
		problem("Pre-update snapshot failed: " + strs.Sentence(err.Error()) + " Continuing with update.")
	case taken.Snapshot == "":
		problem("Nothing to snapshot before the update.")
	default:
		say("Created snapshot " + taken.Snapshot + ". Restore with /snapshot restore " + taken.Snapshot + ".")
		b.vouch(ctx, taken.Snapshot, problem)
		if m, _, err := b.read(folder{dir: b.snapshotDir(taken.Snapshot)}); err == nil {
			holding(m, held)
		}
	}
	if mode == backupconfig.Full {
		say("Creating full backup...")
		started := time.Now()
		var made Made
		err = b.exclusive(ctx, updateWait, func() error {
			var err error
			made, err = b.create(ctx, Ask{}, ByUpdate, local, nil)
			return err
		})
		switch {
		case err != nil:
			problem("Pre-update full backup failed: " + strs.Sentence(err.Error()) + " Continuing with update.")
		case made.Incomplete():
			taken.Archive = made.Path
			holding(made.Manifest, held)
			problem(fmt.Sprintf("Pre-update backup %s is incomplete: %s", filepath.Clean(made.Path), problems(made.Manifest.Failed)))
		default:
			taken.Archive = made.Path
			holding(made.Manifest, held)
			say(fmt.Sprintf("Saved %s (%s, %s).", filepath.Clean(made.Path), strs.Size(float64(made.Size)), strs.Rounded(time.Since(started))))
		}
	}
	b.emergency(ctx, held, &taken, problem, say)
	return taken
}

// holding records every database member name in m into held.
func holding(m *Manifest, held map[string]bool) {
	for _, e := range m.Members {
		if e.Database {
			held[e.Name] = true
		}
	}
}

// emergency creates side-by-side emergency copies for State/Secret databases omitted from held.
// It runs without the backup lock so databases still receive copies if the lock timed out.
func (b *Backup) emergency(ctx context.Context, held map[string]bool, taken *Taken, problem, say func(string)) {
	dbs, err := b.databases()
	if err != nil {
		problem("Could not list databases for pre-update emergency backup: " +
			strs.Sentence(err.Error()))
		return
	}
	for _, db := range dbs {
		if held[db.name] || db.kind == Data {
			continue
		}
		if err := ctx.Err(); err != nil {
			problem("Pre-update emergency backup interrupted: " + strs.Sentence(err.Error()))
			return
		}
		say("Creating emergency copy of " + db.path + " (not included in pre-update backups)...")
		path, size, err := emergencyCopy(ctx, db.path)
		if err != nil {
			log.Warn().Err(err).Str("database", db.path).Msg("Emergency database copy failed, keeping the previous copies")
			problem(fmt.Sprintf("Failed to create emergency copy of %s (previous copies kept): %s", db.path, strs.Sentence(err.Error())))
			continue
		}
		taken.Emergency = append(taken.Emergency, path)
		say(fmt.Sprintf("Saved emergency copy of %s at %s (%s).", db.path, path, strs.Size(float64(size))))
	}
}

// emergencyCopy creates a verified SQLite backup copy next to path, runs PRAGMA quick_check
// when larger than checkLimit, renames it into place, and prunes older copies beyond emergencyKept.
func emergencyCopy(ctx context.Context, path string) (string, int64, error) {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+emergencyInfix
	reclaimEmergency(dir, prefix)
	at := time.Now().UTC()
	name := fmt.Sprintf("%s%s-%06dZ-%d", prefix, at.Format("2006-01-02T15-04-05"), at.Nanosecond()/1000, os.Getpid())
	destination, staged := filepath.Join(dir, name+".bak"), filepath.Join(dir, name+".partial")
	// Always remove the staging file and any SQLite sidecars on exit.
	defer sqlitex.Remove(staged)
	if err := sqlitex.Copy(ctx, path, staged, copyWait); err != nil {
		return "", 0, err
	}
	if verdict := sqlitex.Check(ctx, staged, true, true, checkLimit); verdict.Valid != sqlitex.Good {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		return "", 0, fmt.Errorf("Database verification failed: %s", strs.Sentence(verdict.Message))
	}
	info, err := os.Stat(staged)
	if err != nil {
		return "", 0, err
	}
	if info.Size() > checkLimit {
		if err := emergencyQuickCheck(ctx, staged); err != nil {
			return "", 0, err
		}
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, destination) }); err != nil {
		return "", 0, err
	}
	sqlitex.Settle(destination)
	pruneEmergency(dir, prefix)
	return destination, info.Size(), nil
}

// emergencyQuickCheck runs read-only PRAGMA quick_check on path.
func emergencyQuickCheck(ctx context.Context, path string) error {
	uri, err := sqlitex.URI(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		found = append(found, line)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(found) == 1 && found[0] == "ok" {
		return nil
	}
	return fmt.Errorf("Quick check failed: %s.", strings.Join(found, "; "))
}

// reclaimEmergency deletes abandoned emergency staging files older than abandonedStaging.
func reclaimEmergency(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	horizon := time.Now().Add(-abandonedStaging)
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasPrefix(name, prefix) || !strings.Contains(name, ".partial") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(horizon) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// pruneEmergency deletes older emergency .bak copies beyond emergencyKept, keeping newest by filename timestamp.
func pruneEmergency(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var copies []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".bak") && entry.Type().IsRegular() {
			copies = append(copies, name)
		}
	}
	slices.Sort(copies)
	slices.Reverse(copies)
	for _, stale := range copies[min(emergencyKept, len(copies)):] {
		if err := os.Remove(filepath.Join(dir, stale)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Err(err).Str("copy", stale).Msg("Failed to remove old emergency copy")
		}
	}
}

// vouch checks live databases after taking snapshot id and warns whether id contains a valid copy for post-update repair.
func (b *Backup) vouch(ctx context.Context, id string, problem func(string)) {
	found, err := b.Check(ctx)
	if err != nil || len(found) == 0 {
		return
	}
	dbs, err := b.databases()
	if err != nil {
		return
	}
	verdict, err := b.Verify(ctx, b.snapshotDir(id), nil)
	if err != nil {
		return
	}
	for _, d := range found {
		good := false
		for _, db := range dbs {
			if db.path == d.Path && verdict.Manifest.Holds(db.name) {
				good = !slices.ContainsFunc(verdict.Problems, func(p string) bool { return strings.HasPrefix(p, db.name) })
			}
		}
		if good {
			problem(fmt.Sprintf("%s is damaged: %s The snapshot holds a valid copy that will be restored after the update.", d.Path,
				d.Problem))
			continue
		}
		problem(fmt.Sprintf("%s is damaged: %s The snapshot does not hold a valid copy either. Try an older snapshot or archive.", d.Path,
			d.Problem))
	}
}
