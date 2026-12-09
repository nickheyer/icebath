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

	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// exitsFile is the file in the logs folder that lists the processes that ended without stopping, and exitsKept is the number of entries
// the file keeps
const (
	exitsFile = "exits.json"
	exitsKept = 20
)

// Exit describes an icebath process that ended without stopping
type Exit struct {
	PID int `json:"pid"`
	// Purpose is server for icebath server, window for a terminal, or command for a command that ran once
	Purpose string `json:"purpose"`
	Version string `json:"version"`
	// Profile lists the profiles that its windows used. It is empty for icebath server
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
	// Found is when another process found that the process was gone without having stopped
	Found time.Time `json:"found,omitzero"`
	// Crashed reports whether the runtime wrote crash.log after the process started. crash.log has the last output from the process
	// before it died
	Crashed bool `json:"crashed,omitempty"`
	// Code and Reason give the exit code and reason recorded by the process right before it ended itself, such as launch.RestartExit and
	// launch.StartupStalled when the startup watchdog ended a server start that stalled. A process that ended without recording an exit
	// leaves them zero and empty
	Code   int    `json:"exit_code,omitempty"`
	Reason string `json:"exit_reason,omitempty"`
	// Exited is when the process recorded its exit. It is zero when the process did not record an exit
	Exited time.Time `json:"exited,omitzero"`
}

// Kind returns the process kind in user words: terminal, server or command
func (e Exit) Kind() string {
	if e.Purpose == running.AsWindow {
		return "terminal"
	}
	return e.Purpose
}

// Why returns a sentence about the exit that the process recorded right before it ended itself, without a final period. It returns an
// empty string when the process did not record an exit reason
func (e Exit) Why() string {
	switch e.Reason {
	case "":
		return ""
	case launch.StartupStalled:
		return "The startup watchdog ended it with exit code " + strconv.Itoa(e.Code) + " because it did not start serving within the " +
			"startup timeout, so that a service manager can start it again. The goroutine stacks from that moment are in " +
			"startup-watchdog.log in the logs folder"
	}
	return "It ended itself with exit code " + strconv.Itoa(e.Code) + " and gave the reason " + e.Reason
}

// begin writes a log line that this process started, then reports each process in the settings folder that ended without stopping
func (l *Logs) begin(serving bool) {
	purpose := running.AsWindow
	if serving {
		purpose = running.AsServer
	}
	log.Info().Int("pid", os.Getpid()).Str("as", purpose).Msg("icebath started")
	l.ended()
}

// end writes a log line that this process stopped, with its run time
func (l *Logs) end(started time.Time) {
	log.Info().Int("pid", os.Getpid()).Dur("ran", time.Since(started).Round(time.Second)).Msg("icebath stopped")
}

// ended finds the processes in the settings folder that ended without closing their record, writes each to the log, reports each to the
// user and keeps them in exits.json. A process that recorded its exit reason right before it ended itself is reported with that reason
func (l *Logs) ended() {
	// A process that reports nothing to the user, such as a shell completion, leaves the records to a process that does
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
			Started: dead.Started, Found: cmp.Or(dead.Found, time.Now()), Code: dead.ExitCode, Reason: dead.ExitReason, Exited: dead.Exited}
		// A process that recorded its exit ended itself, so a crash.log written after it started comes from another process
		exit.Crashed = exit.Reason == "" && crashed.After(dead.Started)
		found = append(found, exit)
		started := exit.Started.Local().Format(time.DateTime)
		said := "An icebath " + exit.Kind() + " that started at " + started + " ended without stopping, as when it is killed or the " +
			"computer loses power"
		switch {
		case exit.Reason != "":
			said = "An icebath " + exit.Kind() + " that started at " + started + " ended itself at " +
				cmp.Or(exit.Exited, exit.Found).Local().Format(time.DateTime) + ". " + exit.Why()
		case exit.Crashed:
			said = "An icebath " + exit.Kind() + " that started at " + started + " crashed. crash.log has its last output"
		}
		// Records that waited for their profile secrets when the process ended were never written
		mark := waitingMark(l.Folder(), dead.PID)
		if info, err := os.Stat(mark); err == nil {
			if !info.ModTime().Before(dead.Started) {
				said += ". Its last records are missing from its log because it exited before its secrets were loaded"
			}
			os.Remove(mark)
		}
		told[dead.PID] = true
		event := log.Error().Int("pid", exit.PID).Str("as", exit.Purpose).Str("version", exit.Version).Str("working_on", exit.Profile)
		if exit.Reason != "" {
			event = event.Int("exit_code", exit.Code).Str("exit_reason", exit.Reason)
		}
		event.Msg(said)
		l.tell(said + ".")
	}
	if len(found) > 0 {
		l.keep(found)
	}
	// The marks for processes that are gone and were reported before, or that will never be reported, are removed
	marks, _ := filepath.Glob(filepath.Join(l.Folder(), waitingPrefix+"*"))
	for _, mark := range marks {
		if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(mark), waitingPrefix)); err == nil && !told[pid] && pid != os.Getpid() &&
			proc.Gone(pid) {
			os.Remove(mark)
		}
	}
}

// waitingPrefix starts the mark name for a process with records that wait for their profile secrets, and the process pid follows it
const waitingPrefix = ".waiting-"

// waitingMark returns the file in the logs folder that exists while records from the process with the pid wait for their profile
// secrets, so the next start reports a process that ends before it writes them
func waitingMark(dir string, pid int) string {
	return filepath.Join(dir, waitingPrefix+strconv.Itoa(pid))
}

// keep adds the processes found ended to the processes that exits.json keeps, and drops the oldest entries past exitsKept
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

// Exits returns the icebath processes for this settings folder that ended without stopping, up to exitsKept, with the latest found last
func (l *Logs) Exits() []Exit {
	exits, _ := fsx.ReadJSON[[]Exit](l.Path(exitsFile))
	return exits
}
