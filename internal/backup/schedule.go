package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Last records the most recent scheduled backup attempt across icebath processes.
type Last struct {
	At time.Time `json:"at"`
	// Fields What and Taken record the backup mode (snapshot or full) and the snapshot ID or archive path.
	What  string `json:"what"`
	Taken string `json:"taken,omitempty"`
	// Failure records any error message if the scheduled backup failed or was incomplete.
	Failure string `json:"failure,omitempty"`
}

// lastPath returns the path to the schedule state JSON file.
func (b *Backup) lastPath() string {
	return filepath.Join(b.own(), "schedule.json")
}

// Last returns the last recorded scheduled backup state, or false if none exists.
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

// Next returns when the next scheduled backup is due, or false if scheduled backups are disabled.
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

// scheduled runs a due scheduled backup under the cross-process backup lock when this process owns scheduling.
func (b *Backup) scheduled(ctx context.Context) {
	what := b.config.GetString(backupconfig.Schedule)
	if what == backupconfig.Off || !b.runner.HasScheduled() {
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
					last.Failure = "Incomplete backup: " + problems(made.Manifest.Failed)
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
			log.Warn().Str("what", what).Str("failure", last.Failure).Msg("Scheduled backup completed with errors")
		}
		data, err := json.Marshal(last)
		if err != nil {
			return err
		}
		return fsx.Write(b.lastPath(), data, 0o600)
	})
	if err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
		log.Warn().Err(err).Msg("Scheduled backup failed")
	}
}
