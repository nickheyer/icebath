package logs

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// exitsFile stores recent unexpected process exits, capped at exitsKept entries.
const (
	exitsFile = "exits.json"
	exitsKept = 20
)

// Exit classifications ordered from most to least severe.
const (
	ExitOOMGroup      = "oom_kill_cgroup"
	ExitMemoryStarved = "watchdog_memory_starved"
	ExitWatchdog      = "watchdog"
	ExitOOMHost       = "oom_kill_host"
	ExitSuspectedOOM  = "suspected_oom"
	ExitUnclean       = "unclean"
	ExitNone          = "none"
	ExitUnknown       = "unknown"
)

// ExitClasses lists exit classifications in gauge metric order.
var ExitClasses = []string{ExitOOMGroup, ExitMemoryStarved, ExitWatchdog, ExitOOMHost, ExitSuspectedOOM, ExitUnclean, ExitNone, ExitUnknown}

// Exit reason and pressure level strings mirrored from diagnostics and monitoring to avoid import cycles.
const (
	memoryReason  = "memory"
	criticalLevel = "critical"
)

// previous stores the computed exit classification for the prior server process once logs open.
var previous atomic.Pointer[string]

// PreviousExit returns the exit classification for the most recent server process that ended before this process started.
func PreviousExit() string {
	if class := previous.Load(); class != nil {
		return *class
	}
	return ExitUnknown
}

// kills captures OOM kill counters and cgroup identity at process startup.
type kills struct {
	group, host int64
	cgroup      uint64
	read        bool
	at          time.Time
}

func killsNow() kills {
	group, host, read := proc.OOMKills()
	cgroup, _ := proc.OOMGroup()
	return kills{group: group, host: host, cgroup: cgroup, read: read, at: time.Now()}
}

// oomWindow bounds how long after a process sample an OOM counter increase is attributed to that process.
const oomWindow = 15 * time.Minute

// exitClass classifies how a process exited using its exit record and OOM counter changes within oomWindow.
func exitClass(p running.Process, now kills) string {
	critical := p.Pressure == criticalLevel
	watchdog := p.ExitReason == launch.StartupStalled || p.ExitReason == memoryReason
	starved := p.ExitReason == memoryReason || watchdog && critical
	unclean := !p.Recorded() && !p.Found.IsZero()
	group, host := false, false
	recent := !p.Sampled.IsZero() && !now.at.Before(p.Sampled) && now.at.Sub(p.Sampled) <= oomWindow
	if unclean && now.read && p.Pressure != "" && recent && p.SameBoot() {
		if p.Cgroup != 0 && p.Cgroup == now.cgroup {
			group = p.OOMGroup >= 0 && now.group > p.OOMGroup
		} else {
			host = p.OOMHost >= 0 && now.host > p.OOMHost
		}
	}
	switch {
	case group:
		return ExitOOMGroup
	case starved:
		return ExitMemoryStarved
	case watchdog:
		return ExitWatchdog
	case host:
		return ExitOOMHost
	case unclean && critical:
		return ExitSuspectedOOM
	case unclean:
		return ExitUnclean
	}
	return ExitNone
}

// memoryWords returns a diagnostic suffix describing OOM evidence for unrecorded exits.
func memoryWords(class string) string {
	switch class {
	case ExitOOMGroup:
		return ". A process in its cgroup was OOM-killed after its last check, indicating an OOM kill"
	case ExitOOMHost:
		return ". A host process was OOM-killed after its last check, which may have been this process"
	case ExitSuspectedOOM:
		return ". Host memory was critical at its last check, indicating a likely OOM kill"
	}
	return ""
}

// Exit describes an icebath process that terminated unexpectedly.
type Exit struct {
	PID int `json:"pid"`
	// Purpose is "server", "window", or "command".
	Purpose string `json:"purpose"`
	Version string `json:"version"`
	// Profile lists profiles used by windows in this process, or is empty for servers.
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
	// Found is when another process detected this process missing without a clean shutdown.
	Found time.Time `json:"found,omitzero"`
	// Crashed reports whether crash.log was written after this process started.
	Crashed bool `json:"crashed,omitempty"`
	// Code and Reason record self-exit details such as launch.RestartExit and launch.StartupStalled; zero and empty otherwise.
	Code   int    `json:"exit_code,omitempty"`
	Reason string `json:"exit_reason,omitempty"`
	// Exited is when the process recorded its self-exit, or zero if unrecorded.
	Exited time.Time `json:"exited,omitzero"`
}

// Kind returns the user-facing process type ("terminal", "server", or "command").
func (e Exit) Kind() string {
	if e.Purpose == running.AsWindow {
		return "terminal"
	}
	return e.Purpose
}

// Why returns an explanation of a recorded exit reason without a trailing period, or empty string if unrecorded.
func (e Exit) Why() string {
	switch e.Reason {
	case "":
		return ""
	case launch.StartupStalled:
		return "Ended by startup watchdog with exit code " + strconv.Itoa(e.Code) + " after exceeding startup timeout so the service " +
			"manager can restart it. Goroutine stacks are in startup-watchdog.log in the logs folder"
	case memoryReason:
		return "Ended by memory watch with exit code " + strconv.Itoa(e.Code) + " near the memory limit so the service manager can " +
			"restart it. Any memory dump is in the dump folder"
	}
	return "Exited with code " + strconv.Itoa(e.Code) + " (" + e.Reason + ")"
}

// begin logs process startup and reports any prior processes that exited unexpectedly.
func (l *Logs) begin(serving bool) {
	purpose := running.AsWindow
	if serving {
		purpose = running.AsServer
	}
	log.Info().Int("pid", os.Getpid()).Str("as", purpose).Msg("icebath started")
	l.ended()
}

// end logs process shutdown and elapsed runtime.
func (l *Logs) end(started time.Time) {
	log.Info().Int("pid", os.Getpid()).Dur("ran", time.Since(started).Round(time.Second)).Msg("icebath stopped")
}

// ended detects prior processes that disappeared without closing their records, logs and reports them, persists them to exits.json,
// and computes the previous server exit class.
func (l *Logs) ended() {
	// Skip reporting in non-interactive runs like shell completion so interactive runs report the exits.
	if l.tell == nil {
		return
	}
	var crashed time.Time
	if info, err := os.Stat(l.Path(Crashes)); err == nil && info.Size() > 0 {
		crashed = info.ModTime()
	}
	now := killsNow()
	var found []Exit
	told := map[int]bool{}
	for _, dead := range running.Ended(l.config.Dir()) {
		exit := Exit{PID: dead.PID, Purpose: dead.Purpose, Version: dead.Version, Profile: strings.Join(dead.Profiles(), ", "),
			Started: dead.Started, Found: cmp.Or(dead.Found, time.Now()), Code: dead.ExitCode, Reason: dead.ExitReason, Exited: dead.Exited}
		// Self-exits did not trigger crash.log, so any newer crash.log belongs to another process.
		exit.Crashed = exit.Reason == "" && crashed.After(dead.Started)
		found = append(found, exit)
		class := exitClass(dead, now)
		started := exit.Started.Local().Format(time.DateTime)
		said := "icebath " + exit.Kind() + " started at " + started + " exited unexpectedly (killed or host shutdown)" +
			memoryWords(class)
		switch {
		case exit.Reason != "":
			said = "icebath " + exit.Kind() + " started at " + started + " exited at " +
				cmp.Or(exit.Exited, exit.Found).Local().Format(time.DateTime) + ". " + exit.Why()
		case exit.Crashed:
			said = "icebath " + exit.Kind() + " started at " + started + " crashed; see crash.log for output"
		}
		// Missing marker means queued records were never flushed before exit.
		mark := waitingMark(l.Folder(), dead.PID)
		if info, err := os.Stat(mark); err == nil {
			if !info.ModTime().Before(dead.Started) {
				said += ". Final log records are missing because it exited before profile secrets loaded"
			}
			os.Remove(mark)
		}
		told[dead.PID] = true
		event := log.Error().Int("pid", exit.PID).Str("as", exit.Purpose).Str("version", exit.Version).Str("working_on", exit.Profile).
			Str("exit_class", class)
		if exit.Reason != "" {
			event = event.Int("exit_code", exit.Code).Str("exit_reason", exit.Reason)
		}
		event.Msg(said)
		l.tell(said + ".")
	}
	if len(found) > 0 {
		l.keep(found)
	}
	// Read LastServer after running.Ended records newly finished servers.
	class := ExitNone
	if last, ok := running.LastServer(l.config.Dir()); ok && last.Started.Before(l.started) {
		class = exitClass(last, now)
	}
	previous.Store(&class)
	// Clean up stale waiting marks for dead processes.
	marks, _ := filepath.Glob(filepath.Join(l.Folder(), waitingPrefix+"*"))
	for _, mark := range marks {
		if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(mark), waitingPrefix)); err == nil && !told[pid] && pid != os.Getpid() &&
			proc.Gone(pid) {
			os.Remove(mark)
		}
	}
}

// waitingPrefix prefixes marker files for processes with records queued pending secret loading.
const waitingPrefix = ".waiting-"

// waitingMark returns the marker file path for pid.
func waitingMark(dir string, pid int) string {
	return filepath.Join(dir, waitingPrefix+strconv.Itoa(pid))
}

// keep appends newly detected exits to exits.json, retaining the latest exitsKept entries.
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
		log.Warn().Err(err).Msg("Failed to update exits.json")
	}
}

// Exits returns up to exitsKept recorded unexpected exits, ordered from oldest to newest.
func (l *Logs) Exits() []Exit {
	exits, _ := fsx.ReadJSON[[]Exit](l.Path(exitsFile))
	return exits
}
