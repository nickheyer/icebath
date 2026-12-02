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

// Longest a start waits for another process of the settings folder that writes the record of the builds run with it
const ranWait = 10 * time.Second

// A build the processes of an install last ran with the settings folder, and when
type ran struct {
	Build install.Build `json:"build"`
	At    time.Time     `json:"at"`
}

// File of the settings folder that says, by install, the build its processes last ran with it
func (u *Updater) ranPath() string {
	return filepath.Join(u.records(), "ran.json")
}

// Notices at a start that the program of this install is another build than the one its processes last ran with this settings folder, or
// than the one the last install that ran with it ran when this install never did, while no update of icebath put it there: a package
// manager upgraded it, the install script ran again, a file was copied over it. Its first start then owes what the first start after an
// update owes, settled as an update's is. The build run is recorded either way
func (u *Updater) notice(ctx context.Context) {
	id := install.ID()
	b := install.Running()
	release, err := fsx.Lock(ctx, u.ranPath()+".lock", ranWait)
	if err != nil {
		log.Debug().Err(err).Msg("The record of the builds run with the settings folder could not be locked")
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
			log.Debug().Err(err).Msg("The record of the builds run with the settings folder could not be written")
		}
	}
	if !known || last.Build.Version == b.Version && last.Build.Commit == b.Commit {
		return
	}
	if _, owing := u.owing(id); owing {
		return
	}
	in := install.Current()
	o := owed{Update: newID(), Install: id, Program: in.Program, From: last.Build, To: b, Steps: []string{stepDatabases, stepPrograms}}
	o.Digest, _ = fsx.Digest(o.Program)
	if err := u.keepOwed(o); err != nil {
		log.Warn().Err(err).Msg("What the first start of a new program owes could not be written")
		return
	}
	by := "without an update of icebath"
	if in.Steward != "" {
		by = "by " + in.Steward
	}
	u.note(o.Update, "icebath "+last.Build.Shown()+" was replaced by "+b.Shown()+" "+by+", so this first start of it checks the databases "+
		"and brings the programs features installed to the versions it pins.")
}
