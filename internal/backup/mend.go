package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A database a feature keeps that failed its check, and what came of mending it
type Damage struct {
	// Profile it is of, empty for one every profile shares. What a user calls it. Where it is
	Profile, Title, Path string
	Problem              string
	// Newest snapshot holding a good copy of it, which a repair restores. Empty when none does
	Copy string
	// Snapshot a good copy was restored from, empty when none was. Why it could not be restored
	Restored, Failure string
}

// Size past which a check of a database reads its header and its schema in place of the full integrity check, which a file this big takes too long for
const checkLimit = 2 << 30

// Every database the features of this installation keep, of every profile and what they share
func (b *Backup) databases() ([]member, error) {
	names, err := b.named(nil)
	if err != nil {
		return nil, err
	}
	parts, err := b.parts(names, true)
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

// Every database every feature keeps that fails SQLite's check or its feature's own, each with the newest snapshot holding a good copy of
// it, changing nothing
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
			if scratch, err = os.MkdirTemp("", "icebath-check-"); err != nil {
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

// Why the database in use can't be used, empty when it can
func (b *Backup) health(ctx context.Context, db member) string {
	switch verdict := sqlitex.Check(ctx, db.path, true, true, checkLimit); verdict.Valid {
	case sqlitex.Bad:
		return strs.Sentence(verdict.Message)
	case sqlitex.Unknown:
		// A database SQLite could not read at the moment says nothing of its bytes, so nothing is restored over it and the next check looks again
		log.Warn().Str("database", db.path).Str("reason", verdict.Message).Msg("A database could not be checked at the moment, so it was left as it is")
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

// The damage of a database as a user reads it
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

// Checks every database every feature keeps, and restores each that fails from the newest snapshot holding a good copy of it, the
// profile it is of held from renames and deletes while nothing runs in it: what it found, none when every database is whole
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
			say(fmt.Sprintf("Restored %s from the snapshot %s.", d.Path, d.Restored))
		case d.Failure != "":
			say(fmt.Sprintf("%s could not be restored: %s", d.Path, d.Failure))
		}
	}
	return found, nil
}

// The newest snapshot of this installation holding a copy of the database that SQLite and its feature find whole, with that copy; false
// when none does. Copies are checked in scratch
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

// Restores the damaged database from the newest snapshot holding a copy of it that SQLite and its feature find whole, the profile it is
// of held from renames and deletes, every profile for one they share
func (b *Backup) mendOne(ctx context.Context, db member, snapshots []Snapshot, d *Damage) error {
	scratch, err := os.MkdirTemp("", "icebath-mend-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	s, e, ok := b.goodCopy(ctx, db, snapshots, scratch)
	if !ok {
		return errors.New("No snapshot has a good copy. Repair it with its feature's own tool, or restore an archive.")
	}
	scope := Scope{Shared: d.Profile == ""}
	held := []string{d.Profile}
	if d.Profile == "" {
		if held, err = b.profiles.Names(); err != nil {
			return err
		}
	} else {
		scope.Profiles = held
	}
	return b.exclusive(ctx, time.Minute, func() error {
		_, err := b.profiles.Hold(held, "", true, func() error {
			// What SQLite can still read of the damaged file is kept beside it, for a user who wants to look into what was lost
			aside := db.path + ".damaged-" + time.Now().UTC().Format(stamp) + ".bak"
			if err := sqlitex.Copy(ctx, db.path, aside, copyWait); err != nil {
				log.Warn().Str("database", db.path).Err(err).Msg("No copy of a damaged database could be kept before it was restored")
			}
			if err := b.release(scope); err != nil {
				log.Warn().Err(err).Msg("A feature could not release its files before a database repair")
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

// Checks every database every feature keeps after an update, restoring one that fails from the newest snapshot holding a good copy while
// Repair from snapshots is on, each step said as a line a user reads: what it found, none when every database is whole
func (b *Backup) AfterUpdate(ctx context.Context, say func(line string)) []Damage {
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
			say(fmt.Sprintf("%s is damaged: %s Restore it from a snapshot in /snapshot.", d.Path, d.Problem))
		}
	}
	if err != nil {
		say("The databases could not all be checked after the update: " + strs.Sentence(err.Error()))
	}
	return found
}
