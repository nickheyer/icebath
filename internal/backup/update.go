package backup

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What was kept before an update: the id of the snapshot of every profile, the archive when a full backup was taken, and what went wrong,
// each a sentence. Never a failure: an update goes on whatever it says
type Taken struct {
	Snapshot string
	Archive  string
	Problems []string
}

// How long the backup before an update waits for a backup or a restore going on
const updateWait = time.Minute

// BeforeUpdate takes what the user asked for this update, or what Before an update says when mode is empty: off takes nothing, snapshot
// takes the snapshot of every profile, and full takes the snapshot and an archive of everything in the archive folder, with keys and
// passwords because the archive stays on this computer. It reports a database the snapshot finds damaged, and whether the snapshot has a
// good copy of it. Each step is reported to the user through say, which may be nil.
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
	switch {
	case err != nil:
		problem("No snapshot was taken before the update: " + strs.Sentence(err.Error()) + " The update goes on without one.")
	case taken.Snapshot == "":
		problem("There was nothing to take a snapshot of before the update.")
	default:
		say("Took the snapshot " + taken.Snapshot + ". /snapshot restore " + taken.Snapshot + " brings it back.")
		b.vouch(ctx, taken.Snapshot, problem)
	}
	if mode != backupconfig.Full {
		return taken
	}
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
		problem(fmt.Sprintf("The full backup %s is incomplete: %s", filepath.Clean(made.Path), problems(made.Manifest.Failed)))
	default:
		taken.Archive = made.Path
		say(fmt.Sprintf("Saved %s (%s, %s).", filepath.Clean(made.Path), strs.Size(float64(made.Size)), strs.Rounded(time.Since(started))))
	}
	return taken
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
