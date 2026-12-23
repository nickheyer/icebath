package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Damage describes a database that failed validation and any snapshot recovery result.
type Damage struct {
	// Profile is the owning profile name, or empty for shared databases.
	Profile, Title, Path string
	Problem              string
	// Copy is the newest snapshot ID containing a valid copy, or empty if none exists.
	Copy string
	// Restored is the snapshot ID restored from, and Failure describes any repair error.
	Restored, Failure string
}

// checkLimit is the byte size above which database checks inspect header/schema only instead of full integrity_check.
const checkLimit = 2 << 30

// databases lists all SQLite database members across every profile and shared storage.
func (b *Backup) databases() ([]member, error) {
	names, err := b.named(nil)
	if err != nil {
		return nil, err
	}
	// The default profile is listed whether or not it has a folder yet.
	parts, err := b.parts(b.present(names), true)
	if err != nil {
		return nil, err
	}
	var out []member
	for _, m := range b.plan(parts, whole).members {
		if m.database {
			out = append(out, m)
		}
	}
	return out, nil
}

// Check inspects every registered database with SQLite and feature checks without modifying files.
func (b *Backup) Check(ctx context.Context) ([]Damage, error) {
	dbs, err := b.databases()
	if err != nil {
		return nil, err
	}
	var out []Damage
	var snapshots []Snapshot
	scratch := ""
	defer func() {
		if scratch != "" {
			os.RemoveAll(scratch)
		}
	}()
	for _, db := range dbs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		problem := b.health(ctx, db)
		if problem == "" {
			continue
		}
		d := b.damage(db, problem)
		if scratch == "" {
			if scratch, err = b.scratch(nil); err != nil {
				return out, err
			}
			if snapshots, err = b.Snapshots(); err != nil {
				return out, err
			}
		}
		if s, _, ok := b.goodCopy(ctx, db, snapshots, scratch); ok {
			d.Copy = s.ID
		}
		out = append(out, d)
	}
	return out, nil
}

// health validates the live database at db.path, returning a problem message or "" if healthy or inconclusive.
func (b *Backup) health(ctx context.Context, db member) string {
	switch verdict := sqlitex.Check(ctx, db.path, true, true, checkLimit); verdict.Valid {
	case sqlitex.Bad:
		return strs.Sentence(verdict.Message)
	case sqlitex.Unknown:
		// Treat transient/inconclusive read failures as unknown so healthy busy databases are not overwritten.
		log.Warn().Str("database", db.path).Str("reason", verdict.Message).Msg("Database check was inconclusive, leaving database untouched")
		return ""
	}
	cfg, at := b.placed(Entry{Name: db.name, Kind: db.kind.String(), Database: true, Title: db.title})
	for _, checker := range capable[Checker](&b.Registry) {
		if problem := checker.Check(ctx, cfg, at, db.path); problem != "" {
			return strs.Full(problem)
		}
	}
	return ""
}

// damage constructs a Damage record from a database member and problem string.
func (b *Backup) damage(db member, problem string) Damage {
	d := Damage{Title: db.title, Path: db.path, Problem: problem}
	if rest, ok := strings.CutPrefix(db.name, profilesPart+"/"); ok {
		d.Profile, _, _ = strings.Cut(rest, "/")
	}
	if d.Title == "" {
		d.Title = strings.TrimPrefix(db.name, sharedPart+"/")
	}
	return d
}

// Mend checks all registered databases and restores any damaged databases from the newest valid snapshot.
func (b *Backup) Mend(ctx context.Context, say func(line string)) ([]Damage, error) {
	if say == nil {
		say = func(string) {}
	}
	found, err := b.Check(ctx)
	if err != nil || len(found) == 0 {
		return found, err
	}
	dbs, err := b.databases()
	if err != nil {
		return found, err
	}
	snapshots, err := b.Snapshots()
	if err != nil {
		return found, err
	}
	for i := range found {
		d := &found[i]
		say(fmt.Sprintf("%s is damaged: %s", d.Path, d.Problem))
		var db member
		for _, candidate := range dbs {
			if candidate.path == d.Path {
				db = candidate
			}
		}
		if err := b.mendOne(ctx, db, snapshots, d); err != nil {
			d.Failure = strs.Sentence(err.Error())
		}
		switch {
		case d.Restored != "":
			say(fmt.Sprintf("Restored %s from snapshot %s.", d.Path, d.Restored))
		case d.Failure != "":
			say(fmt.Sprintf("Failed to restore %s: %s", d.Path, d.Failure))
		}
	}
	return found, nil
}

// MendPath checks and repairs a single registered database at path without touching sibling databases.
// It returns false when path is already healthy.
func (b *Backup) MendPath(ctx context.Context, path string) (Damage, bool, error) {
	dbs, err := b.databases()
	if err != nil {
		return Damage{}, false, err
	}
	clean := filepath.Clean(path)
	resolved := fsx.Resolved(clean)
	var db member
	matched := false
	for _, candidate := range dbs {
		if filepath.Clean(candidate.path) == clean || fsx.Resolved(candidate.path) == resolved {
			db, matched = candidate, true
			break
		}
	}
	if !matched {
		return Damage{Path: path}, false, fmt.Errorf("%s is no longer a registered database, so it was not repaired.", filepath.Clean(path))
	}
	problem := b.health(ctx, db)
	if problem == "" {
		return Damage{Path: db.path}, false, nil
	}
	d := b.damage(db, problem)
	snapshots, err := b.Snapshots()
	if err != nil {
		return d, true, err
	}
	if err := b.mendOne(ctx, db, snapshots, &d); err != nil {
		d.Failure = strs.Sentence(err.Error())
	}
	return d, true, nil
}

// goodCopy finds the newest trusted snapshot containing a valid copy of db, validating copies in scratch.
func (b *Backup) goodCopy(ctx context.Context, db member, snapshots []Snapshot, scratch string) (Snapshot, Entry, bool) {
	for _, s := range snapshots {
		if s.Manifest == nil || s.Signer < Trusted {
			continue
		}
		for _, e := range s.Manifest.Members {
			if e.Name == db.name && e.Database && b.check(ctx, folder{dir: s.Dir}, e, scratch) == "" {
				return s, e, true
			}
		}
	}
	return Snapshot{}, Entry{}, false
}

// mendOne restores a damaged database from its newest valid snapshot under profile and backup locks.
func (b *Backup) mendOne(ctx context.Context, db member, snapshots []Snapshot, d *Damage) error {
	scratch, err := os.MkdirTemp("", "icebath-mend-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	s, e, ok := b.goodCopy(ctx, db, snapshots, scratch)
	if !ok {
		return errors.New("No snapshot contains a valid copy. Repair the database with its feature tool or restore an archive.")
	}
	scope := Scope{Shared: d.Profile == ""}
	held := []string{d.Profile}
	if d.Profile == "" {
		if held, err = b.profileNames(); err != nil {
			return err
		}
	} else {
		scope.Profiles = held
	}
	return b.exclusive(ctx, time.Minute, func() error {
		_, err := b.hold(held, "", true, func() error {
			// Save any still-readable data from the damaged file beside it before overwriting.
			at := time.Now().UTC()
			aside := fmt.Sprintf("%s%s%s-%06dZ.bak", db.path, damagedInfix, at.Format(stamp), at.Nanosecond()/1000)
			if err := sqlitex.Copy(ctx, db.path, aside, copyWait); err != nil {
				log.Warn().Str("database", db.path).Err(err).Msg("Failed to save backup copy of damaged database before restoring")
			} else {
				pruneEmergency(filepath.Dir(db.path), filepath.Base(db.path)+damagedInfix)
			}
			if err := b.release(scope); err != nil {
				log.Warn().Err(err).Msg("Feature failed to release files before database repair")
			}
			defer func() {
				b.restored(scope)
				b.markRestored(scope)
			}()
			return b.restoreCopy(ctx, e, folder{dir: s.Dir}.path(e.Name), db.path, nil)
		})
		if err == nil {
			d.Restored = s.ID
		}
		return err
	})
}

// AfterUpdate checks all databases after an update, automatically repairing damaged databases when Mend is enabled, then lets every
// Healer repair field-level damage in each profile against before, the pre-update snapshot (skipped when no snapshot was taken).
func (b *Backup) AfterUpdate(ctx context.Context, before string, say func(line string)) []Damage {
	if say == nil {
		say = func(string) {}
	}
	var found []Damage
	var err error
	if b.config.GetBool(backupconfig.Mend) {
		found, err = b.Mend(ctx, say)
	} else {
		found, err = b.Check(ctx)
		for _, d := range found {
			say(fmt.Sprintf("%s is damaged: %s Restore it from a snapshot via /snapshot.", d.Path, d.Problem))
		}
	}
	if err != nil {
		say("Some databases could not be checked after the update: " + strs.Sentence(err.Error()))
	}
	b.heal(ctx, before, say)
	return found
}

// heal runs every Healer over every profile against the pre-update snapshot before. A count-based check passes damage that keeps the
// number of records, such as a job prompt replaced by the job's name, so each feature compares its own fields.
func (b *Backup) heal(ctx context.Context, before string, say func(line string)) {
	healers := capable[Healer](&b.Registry)
	if before == "" || len(healers) == 0 {
		return
	}
	names, err := b.profiles.Names()
	if err != nil {
		say("Profiles could not be listed to check for damage the update did: " + strs.Sentence(err.Error()))
		return
	}
	for _, name := range names {
		cfg := b.config.In(name)
		earlier := func(rel string) ([]byte, error) { return b.Earlier(before, name, rel) }
		for _, healer := range healers {
			lines, err := healer.Heal(ctx, cfg, earlier)
			for _, line := range lines {
				say("Profile " + name + ": " + line)
			}
			if err != nil {
				say(fmt.Sprintf("The files of profile %s could not be compared with pre-update snapshot %s: %s", name, before,
					strs.Sentence(err.Error())))
			}
		}
	}
}
