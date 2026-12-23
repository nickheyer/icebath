package update

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ranWait is the lock timeout when updating the ran build record.
const ranWait = 10 * time.Second

// ran records the most recent build run by an installation.
type ran struct {
	Build install.Build `json:"build"`
	At    time.Time     `json:"at"`
}

// ranPath returns the path to the build history file in the settings directory.
func (u *Updater) ranPath() string {
	return filepath.Join(u.records(), "ran.json")
}

// notice detects out-of-band binary replacements on startup and queues post-update tasks (database checks and program updates). When
// the record already lists this start's build, and no other installation ran after it, the start changes nothing that any reader uses,
// so it neither locks nor writes. Every other start writes its record to disk under the lock, releases the lock, and then queues the
// tasks.
func (u *Updater) notice(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	id := install.ID()
	b := install.Running()
	if data, err := os.ReadFile(u.ranPath()); err == nil {
		var builds map[string]ran
		if json.Unmarshal(data, &builds) == nil && recorded(builds, id, b) {
			return
		}
	}
	release, err := fsx.Lock(ctx, u.ranPath()+".lock", ranWait)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to lock build history record")
		return
	}
	builds := map[string]ran{}
	if data, err := os.ReadFile(u.ranPath()); err == nil {
		json.Unmarshal(data, &builds)
	}
	last, known := builds[id]
	if !known {
		for other, record := range builds {
			if other != id && (!known || record.At.After(last.At)) {
				last, known = record, true
			}
		}
	}
	builds[id] = ran{Build: b, At: time.Now()}
	if data, err := json.MarshalIndent(builds, "", "  "); err == nil {
		if err := fsx.Write(u.ranPath(), data, 0o600); err != nil {
			log.Debug().Err(err).Msg("Failed to write build history record")
		}
	}
	release()
	if !known || last.Build.Version == b.Version && last.Build.Commit == b.Commit {
		return
	}
	if _, owing := u.owing(id); owing {
		return
	}
	program := install.Program()
	o := owed{Update: updateID(), Install: id, Program: program, From: last.Build, To: b, Steps: []string{stepDatabases, stepPrograms}}
	o.Digest, _ = fsx.Digest(o.Program)
	if err := u.keepOwed(o); err != nil {
		log.Warn().Err(err).Msg("Failed to write post-update tasks for new binary")
		return
	}
	// The package managers are asked who replaced the binary only for this line, so a stop that cuts their answer short leaves it out.
	by := " without an icebath update"
	if in := install.Of(ctx, program); ctx.Err() != nil {
		by = ""
	} else if in.Steward != "" {
		by = " by " + in.Steward
	}
	u.note(o.Update, "icebath "+last.Build.Shown()+" was replaced by "+b.Shown()+by+", queuing database checks and managed "+
		"program updates on startup.")
}

// recorded reports whether builds already records b for installation id, and no other installation ran after it. Writing that record
// again would only move its At, which serves only to order the records for different installations, and that order would not change.
func recorded(builds map[string]ran, id string, b install.Build) bool {
	mine, ok := builds[id]
	if !ok || !sameBuild(mine.Build, b) {
		return false
	}
	for other, record := range builds {
		if other != id && record.At.After(mine.At) {
			return false
		}
	}
	return true
}

// sameBuild reports whether a and b describe the same build, comparing their commit times as instants.
func sameBuild(a, b install.Build) bool {
	at, bt := a.Time, b.Time
	a.Time, b.Time = time.Time{}, time.Time{}
	return a == b && at.Equal(bt)
}
