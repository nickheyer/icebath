package logs

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// File of the processes that ended without stopping, in the logs folder of the settings folder, and how many it keeps
const (
	exitsFile = "exits.json"
	exitsKept = 20
)

// An icebath process that ended without stopping
type Exit struct {
	PID int `json:"pid"`
	// server for icebath server, window for a terminal, command for a command run once
	Purpose string `json:"purpose"`
	Version string `json:"version"`
	// Profiles its windows were on, empty for icebath server
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
	// When it was found gone without having stopped
	Found time.Time `json:"found,omitzero"`
	// The runtime wrote crash.log after it started, which holds what it said as it died
	Crashed bool `json:"crashed,omitempty"`
}

// What the process was, as a person calls it: terminal, server or command
func (e Exit) Kind() string {
	if e.Purpose == running.AsWindow {
		return "terminal"
	}
	return e.Purpose
}

// Says in the log that this process started, then tells of each process of the settings folder that ended without stopping
func (l *Logs) begin(serving bool) {
	purpose := running.AsWindow
	if serving {
		purpose = running.AsServer
	}
	log.Info().Int("pid", os.Getpid()).Str("as", purpose).Msg("icebath started")
	l.ended()
}

// Says in the log that this process stopped, with how long it ran
func (l *Logs) end(started time.Time) {
	log.Info().Int("pid", os.Getpid()).Dur("ran", time.Since(started).Round(time.Second)).Msg("icebath stopped")
}

// Finds the processes of the settings folder that ended without closing their record, says each in the log and keeps them in exits.json
func (l *Logs) ended() {
	// A process that tells the person nothing, such as a shell completion, leaves the records to one that does
	if l.tell == nil {
		return
	}
	var crashed time.Time
	if info, err := os.Stat(l.Path(Crashes)); err == nil && info.Size() > 0 {
		crashed = info.ModTime()
	}
	var found []Exit
	told := map[int]bool{}
	for _, dead := range running.Ended(l.config.Dir()) {
		exit := Exit{PID: dead.PID, Purpose: dead.Purpose, Version: dead.Version, Profile: strings.Join(dead.Profiles(), ", "),
			Started: dead.Started, Found: cmp.Or(dead.Found, time.Now()), Crashed: crashed.After(dead.Started)}
		found = append(found, exit)
		said := "An icebath " + exit.Kind() + " that started at " + exit.Started.Local().Format(time.DateTime) + " ended without stopping, " +
			"as when it is killed or the computer loses power"
		if exit.Crashed {
			said = "An icebath " + exit.Kind() + " that started at " + exit.Started.Local().Format(time.DateTime) + " crashed. crash.log " +
				"holds what it said as it died"
		}
		// Records it held for the secrets of their profile as it ended were never written
		mark := waitingMark(l.Folder(), dead.PID)
		if info, err := os.Stat(mark); err == nil {
			if !info.ModTime().Before(dead.Started) {
				said += ". Its last records are missing from its log, as it ended while they waited for its secrets to be read"
			}
			os.Remove(mark)
		}
		told[dead.PID] = true
		log.Error().Int("pid", exit.PID).Str("as", exit.Purpose).Str("version", exit.Version).Str("working_on", exit.Profile).Msg(said)
		l.tell(said + ".")
	}
	if len(found) > 0 {
		l.keep(found)
	}
	// The marks of processes that are gone and were told of before, or never will be, are let go
	marks, _ := filepath.Glob(filepath.Join(l.Folder(), waitingPrefix+"*"))
	for _, mark := range marks {
		if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(mark), waitingPrefix)); err == nil && !told[pid] && pid != os.Getpid() &&
			proc.Gone(pid) {
			os.Remove(mark)
		}
	}
}

// Name the mark of a process whose records wait for the secrets of their profile starts with, before its pid
const waitingPrefix = ".waiting-"

// File in the logs folder that is there while records of the process with the pid wait for the secrets of their profile, so a process that
// ends before writing them is told of at the next start
func waitingMark(dir string, pid int) string {
	return filepath.Join(dir, waitingPrefix+strconv.Itoa(pid))
}

// Adds the processes found ended to those exits.json keeps, the oldest past what it keeps dropped
func (l *Logs) keep(found []Exit) {
	err := fsx.UpdateJSON(l.Path(exitsFile), 0o600, func(kept *[]Exit) error {
		for _, exit := range found {
			if !slices.ContainsFunc(*kept, func(e Exit) bool { return e.PID == exit.PID && e.Started.Equal(exit.Started) }) {
				*kept = append(*kept, exit)
			}
		}
		slices.SortStableFunc(*kept, func(a, b Exit) int { return cmp.Compare(a.Found.UnixNano(), b.Found.UnixNano()) })
		*kept = (*kept)[max(len(*kept)-exitsKept, 0):]
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("The processes that ended without stopping could not be kept in exits.json")
	}
}

// The icebath processes of this settings folder that ended without stopping, as many as are kept, the last found last
func (l *Logs) Exits() []Exit {
	exits, _ := fsx.ReadJSON[[]Exit](l.Path(exitsFile))
	return exits
}
