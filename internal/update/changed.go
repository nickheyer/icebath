package update

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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

// notice detects out-of-band binary replacements on startup and queues post-update tasks (database checks and program updates).
func (u *Updater) notice(ctx context.Context) {
	id := install.ID()
	b := install.Running()
	release, err := fsx.Lock(ctx, u.ranPath()+".lock", ranWait)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to lock build history record")
		return
	}
	defer release()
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
	if !known || last.Build.Version == b.Version && last.Build.Commit == b.Commit {
		return
	}
	if _, owing := u.owing(id); owing {
		return
	}
	in := install.Current()
	o := owed{Update: updateID(), Install: id, Program: in.Program, From: last.Build, To: b, Steps: []string{stepDatabases, stepPrograms}}
	o.Digest, _ = fsx.Digest(o.Program)
	if err := u.keepOwed(o); err != nil {
		log.Warn().Err(err).Msg("Failed to write post-update tasks for new binary")
		return
	}
	by := "without an icebath update"
	if in.Steward != "" {
		by = "by " + in.Steward
	}
	u.note(o.Update, "icebath "+last.Build.Shown()+" was replaced by "+b.Shown()+" "+by+", queuing database checks and managed "+
		"program updates on startup.")
}
