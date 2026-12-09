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

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What was kept before an update: the id of the snapshot of every profile, the archive when a full backup was taken, the emergency copies
// made beside the databases neither holds, and what went wrong, each a sentence. Never a failure: an update goes on whatever it says
type Taken struct {
	Snapshot  string
	Archive   string
	Emergency []string
	Problems  []string
}

// How long the backup before an update waits for a backup or a restore going on
const updateWait = time.Minute

const (
	// emergencyInfix names the emergency copy of a database, after the database's own name and before the moment it was made
	emergencyInfix = ".pre-update-emergency-"
	// emergencyKept is how many of the newest emergency copies of one database stay
	emergencyKept = 2
	// abandonedStaging is the age past which the staging copy of an emergency copy has no writer left, as a copy cut short by an ended
	// process can't remove its own, and each one is as large as the database
	abandonedStaging = 2 * time.Hour
)

// BeforeUpdate takes what the user asked for this update, or what Before an update says when mode is empty: off takes nothing, snapshot
// takes the snapshot of every profile, and full takes the snapshot and an archive of everything in the archive folder, with keys and
// passwords because the archive stays on this computer. It reports a database the snapshot finds damaged, and whether the snapshot has a
// good copy of it. Each database a snapshot takes that neither backup holds, because the snapshot failed, missed it or left it out by its
// size, gets an emergency copy beside it. Each step is reported to the user through say, which may be nil.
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
		say("Nothing is backed up before this update.")
		return taken
	}
	problem := func(text string) {
		taken.Problems = append(taken.Problems, text)
		say(text)
	}
	say("Taking a snapshot of every profile...")
	err := b.exclusive(ctx, updateWait, func() error {
		id, err := b.snapshot(ctx, "before update", ByUpdate, Scope{Shared: true})
		taken.Snapshot = id
		return err
	})
	// Databases a backup taken here holds, by their names in it
	held := map[string]bool{}
	switch {
	case err != nil:
		problem("No snapshot was taken before the update: " + strs.Sentence(err.Error()) + " The update goes on without one.")
	case taken.Snapshot == "":
		problem("There was nothing to take a snapshot of before the update.")
	default:
		say("Took the snapshot " + taken.Snapshot + ". /snapshot restore " + taken.Snapshot + " brings it back.")
		b.vouch(ctx, taken.Snapshot, problem)
		if m, _, err := b.read(folder{dir: b.snapshotDir(taken.Snapshot)}); err == nil {
			holding(m, held)
		}
	}
	if mode == backupconfig.Full {
		say("Taking a full backup...")
		started := time.Now()
		var made Made
		err = b.exclusive(ctx, updateWait, func() error {
			var err error
			made, err = b.create(ctx, Ask{}, ByUpdate, local, nil)
			return err
		})
		switch {
		case err != nil:
			problem("No full backup was taken before the update: " + strs.Sentence(err.Error()) + " The update goes on without one.")
		case made.Incomplete():
			taken.Archive = made.Path
			holding(made.Manifest, held)
			problem(fmt.Sprintf("The full backup %s is incomplete: %s", filepath.Clean(made.Path), problems(made.Manifest.Failed)))
		default:
			taken.Archive = made.Path
			holding(made.Manifest, held)
			say(fmt.Sprintf("Saved %s (%s, %s).", filepath.Clean(made.Path), strs.Size(float64(made.Size)), strs.Rounded(time.Since(started))))
		}
	}
	b.emergency(ctx, held, &taken, problem, say)
	return taken
}

// holding marks in held the name of every database the manifest holds
func holding(m *Manifest, held map[string]bool) {
	for _, e := range m.Members {
		if e.Database {
			held[e.Name] = true
		}
	}
}

// emergency makes an emergency copy beside each database of this installation that a snapshot takes and none of the backups taken before
// the update holds, those named in held, each said to the user and listed in taken. A database of data, which only full backups hold, gets
// none. A copy that fails is a problem and keeps the earlier copies. It takes no lock of backups, so a database gets its copy also when the
// snapshot failed because another backup or restore held that lock
func (b *Backup) emergency(ctx context.Context, held map[string]bool, taken *Taken, problem, say func(string)) {
	dbs, err := b.databases()
	if err != nil {
		problem("The databases the backups before the update hold no copy of could not be listed, so none got an emergency copy: " +
			strs.Sentence(err.Error()))
		return
	}
	for _, db := range dbs {
		if held[db.name] || db.kind == Data {
			continue
		}
		if err := ctx.Err(); err != nil {
			problem("The emergency copies before the update stopped: " + strs.Sentence(err.Error()))
			return
		}
		say("Making an emergency copy of " + db.path + ", which no backup taken before the update holds...")
		path, size, err := emergencyCopy(ctx, db.path)
		if err != nil {
			log.Warn().Err(err).Str("database", db.path).Msg("The emergency copy of a database before an update failed, so the earlier copies " +
				"were kept")
			problem(fmt.Sprintf("No emergency copy of %s was made, so the earlier ones were kept: %s", db.path, strs.Sentence(err.Error())))
			continue
		}
		taken.Emergency = append(taken.Emergency, path)
		say(fmt.Sprintf("Kept an emergency copy of %s at %s (%s).", db.path, path, strs.Size(float64(size))))
	}
}

// emergencyCopy publishes a copy of the database at path beside it, named for the moment and this process. The copy goes through SQLite to
// a staging name first, passes its check there as sqlitex.Check judges it, and PRAGMA quick_check too when it is larger than checkLimit,
// where that check reads only the schema, and only then takes its name, so a copy cut short or damaged never looks whole. The folder is
// flushed once the copy has its name, so the name outlives a crash. Staging copies older than abandonedStaging go first, and once the copy
// has its name only the newest emergencyKept stay. It returns the copy's path and size. A copy that fails, or fails its check, returns why
// and keeps every earlier copy
func emergencyCopy(ctx context.Context, path string) (string, int64, error) {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+emergencyInfix
	reclaimEmergency(dir, prefix)
	at := time.Now().UTC()
	name := fmt.Sprintf("%s%s-%06dZ-%d", prefix, at.Format("2006-01-02T15-04-05"), at.Nanosecond()/1000, os.Getpid())
	destination, staged := filepath.Join(dir, name+".bak"), filepath.Join(dir, name+".partial")
	// The staging copy and the journals beside it go whatever happens, after the copy took its name or failed
	defer sqlitex.Remove(staged)
	if err := sqlitex.Copy(ctx, path, staged, copyWait); err != nil {
		return "", 0, err
	}
	if verdict := sqlitex.Check(ctx, staged, true, true, checkLimit); verdict.Valid != sqlitex.Good {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		return "", 0, fmt.Errorf("The copy did not pass its check: %s", strs.Sentence(verdict.Message))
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

// emergencyQuickCheck runs PRAGMA quick_check on the staged emergency copy at path, which this process alone has, on a connection that can't
// write, and returns why the copy fails it, nil when SQLite finds nothing wrong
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
	return fmt.Errorf("The copy did not pass its quick check: %s.", strings.Join(found, "; "))
}

// reclaimEmergency removes the staging copies of emergency copies in dir, and the journals beside them, that went unchanged for
// abandonedStaging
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

// pruneEmergency removes all but the emergencyKept newest emergency copies in dir, the newest by name, which starts with the moment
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
			log.Warn().Err(err).Str("copy", stale).Msg("An old emergency copy of a database could not be removed")
		}
	}
}

// Says the databases in use that fail their check once the snapshot was taken, and whether the snapshot holds a good copy of each, which
// the check after the update restores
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
			problem(fmt.Sprintf("%s is damaged: %s The snapshot holds a good copy, which the check after the update restores.", d.Path,
				d.Problem))
			continue
		}
		problem(fmt.Sprintf("%s is damaged: %s The snapshot has no good copy either. Try an older snapshot or an archive.", d.Path,
			d.Problem))
	}
}
