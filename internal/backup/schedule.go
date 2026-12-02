package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the schedule took last, which every icebath of this computer reads before it takes another
type Last struct {
	At time.Time `json:"at"`
	// What it took, snapshot or full, and the id of the snapshot or the path of the archive
	What  string `json:"what"`
	Taken string `json:"taken,omitempty"`
	// Why it took nothing, empty when it did
	Failure string `json:"failure,omitempty"`
}

// File of what the schedule took last
func (b *Backup) lastPath() string {
	return filepath.Join(b.own(), "schedule.json")
}

// What the schedule took last, false when it never took anything
func (b *Backup) Last() (Last, bool) {
	data, err := os.ReadFile(b.lastPath())
	if err != nil {
		return Last{}, false
	}
	var last Last
	if json.Unmarshal(data, &last) != nil || last.At.IsZero() {
		return Last{}, false
	}
	return last, true
}

// When the schedule takes its next backup, false while it is off
func (b *Backup) Next() (time.Time, bool) {
	if b.config.GetString(backupconfig.Schedule) == backupconfig.Off {
		return time.Time{}, false
	}
	every := b.config.GetDuration(backupconfig.Every)
	last, ok := b.Last()
	if !ok {
		return time.Now(), true
	}
	return last.At.Add(every), true
}

// Takes the backup the schedule owes, in the icebath that runs the schedules of its own profile: every one of them looks, and the first
// to hold the lock of backups and restores takes it, the others finding it taken once they get the lock
func (b *Backup) scheduled(ctx context.Context) {
	what := b.config.GetString(backupconfig.Schedule)
	if what == backupconfig.Off || !b.runner.Scheduling(b.config.Profile()) {
		return
	}
	if next, _ := b.Next(); time.Now().Before(next) {
		return
	}
	err := b.exclusive(ctx, 0, func() error {
		if next, _ := b.Next(); time.Now().Before(next) {
			return nil
		}
		last := Last{At: time.Now().UTC(), What: what}
		switch what {
		case backupconfig.Full:
			made, err := b.create(ctx, Ask{}, BySchedule, archive, nil)
			if err != nil {
				last.Failure = strs.Sentence(err.Error())
			} else {
				last.Taken = made.Path
				if made.Incomplete() {
					last.Failure = "It holds less than it should: " + problems(made.Manifest.Failed, 3)
				}
			}
		default:
			id, err := b.snapshot(ctx, "scheduled", BySchedule, Scope{Shared: true})
			if err != nil {
				last.Failure = strs.Sentence(err.Error())
			}
			last.Taken = id
		}
		if last.Failure != "" {
			log.Warn().Str("what", what).Str("failure", last.Failure).Msg("The scheduled backup did not take all it should")
		}
		data, err := json.Marshal(last)
		if err != nil {
			return err
		}
		return fsx.Write(b.lastPath(), data, 0o600)
	})
	if err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
		log.Warn().Err(err).Msg("The scheduled backup could not be taken")
	}
}
