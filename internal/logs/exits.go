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

	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	memoryReason   = "memory"
	shutdownReason = "shutdown_watchdog"
	livenessReason = "liveness_watchdog"
	criticalLevel  = "critical"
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

// watchdogExit reports whether reason was recorded by one of the watchdogs that end a process: the startup, memory, shutdown or
// liveness watchdog.
func watchdogExit(reason string) bool {
	return reason == launch.StartupStalled || reason == memoryReason || reason == shutdownReason || reason == livenessReason
}

// exitClass classifies how a process exited using its exit record and OOM counter changes within oomWindow.
func exitClass(p running.Process, now kills) string {
	critical := p.Pressure == criticalLevel
	watchdog := watchdogExit(p.ExitReason)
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
	// Purpose is running.AsServer or running.AsEmbedded.
	Purpose string `json:"purpose"`
	Version string `json:"version"`
	// Profile lists the profiles the client windows attending the process used, or is empty when none attended it.
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
	// Found is when another process detected this process missing without a clean shutdown.
	Found time.Time `json:"found,omitzero"`
	// Crashed reports whether crash.log was written after this process started.
	Crashed bool `json:"crashed,omitempty"`
	// Code and Reason record self-exit details such as launch.RestartExit and launch.StartupStalled, zero and empty otherwise.
	Code   int    `json:"exit_code,omitempty"`
	Reason string `json:"exit_reason,omitempty"`
	// Exited is when the process recorded its self-exit, or zero if unrecorded.
	Exited time.Time `json:"exited,omitzero"`
	// Memory is the last memory sample of a process that ended without recording why, nil when it recorded a reason or never sampled.
	Memory *Memory `json:"last_memory,omitempty"`
	// Class is the exit classification, one of the Exit constants, judged when the exit was found.
	Class string `json:"exit_class,omitempty"`
	// Pressure is the host memory pressure level a watchdog exit recorded, which tells a watchdog that fired under memory starvation
	// from one that fired on a hang.
	Pressure string `json:"host_memory_pressure,omitempty"`
}

// Memory is the last heartbeat memory sample of a process, in bytes.
type Memory struct {
	At        time.Time `json:"sampled"`
	Resident  int64     `json:"resident,omitempty"`
	Total     int64     `json:"mem_total,omitempty"`
	Available int64     `json:"mem_available,omitempty"`
	Swap      int64     `json:"swap_used,omitempty"`
}

// Words describes the sample as a sentence fragment without a trailing period.
func (m Memory) Words() string {
	return "At its last heartbeat (" + m.At.Local().Format(time.DateTime) + ") it used " + strs.Bytes(m.Resident) + ", with " +
		strs.Bytes(m.Available) + " of " + strs.Bytes(m.Total) + " memory free and " + strs.Bytes(m.Swap) + " of swap in use"
}

// Kind names the process for user-facing text in lower case, which strs.Capital turns into the start of a sentence: "icebath server" for
// the icebath program, and "program with an embedded icebath server" for a program that runs an icebath server in its own process.
func (e Exit) Kind() string {
	switch e.Purpose {
	case running.AsServer:
		return "icebath server"
	case running.AsEmbedded:
		return "program with an embedded icebath server"
	}
	return "icebath process"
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
	case shutdownReason:
		return "Ended by the shutdown watchdog with exit code " + strconv.Itoa(e.Code) + " after shutdown hung. Goroutine stacks are in " +
			"shutdown-watchdog.log in the logs folder"
	case livenessReason:
		return "Ended by the liveness watchdog with exit code " + strconv.Itoa(e.Code) + " after the server stopped answering, so the " +
			"service manager can restart it. Goroutine stacks are in shutdown-watchdog.log in the logs folder"
	}
	return "Exited with code " + strconv.Itoa(e.Code) + " (" + e.Reason + ")"
}

// begin logs process startup and reports any prior processes that exited unexpectedly.
func (l *Logs) begin() {
	purpose := running.AsServer
	if l.embedded.Load() {
		purpose = running.AsEmbedded
	}
	log.Info().Int("pid", os.Getpid()).Str("as", purpose).Msg("icebath started")
	l.ended()
}

// end logs process shutdown and elapsed runtime.
func (l *Logs) end(started time.Time) {
	log.Info().Int("pid", os.Getpid()).Dur("ran", time.Since(started).Round(time.Second)).Msg("icebath stopped")
}

// ended detects prior processes that disappeared without closing their records, logs them, tells them to whoever Telling named, persists
// them to exits.json, and computes the previous server exit class. Callers hold l.mu.
func (l *Logs) ended() {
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
		if exit.Reason == "" && !dead.Sampled.IsZero() && dead.Total > 0 {
			exit.Memory = &Memory{At: dead.Sampled, Resident: dead.Resident, Total: dead.Total, Available: dead.Available, Swap: dead.Swap}
		}
		class := exitClass(dead, now)
		exit.Class = class
		if watchdogExit(exit.Reason) {
			exit.Pressure = dead.Pressure
		}
		found = append(found, exit)
		started := exit.Started.Local().Format(time.DateTime)
		kind := strs.Capital(exit.Kind())
		said := kind + " started at " + started + " exited unexpectedly (killed or host shutdown)" + memoryWords(class)
		switch {
		case exit.Reason != "":
			said = kind + " started at " + started + " exited at " + cmp.Or(exit.Exited, exit.Found).Local().Format(time.DateTime) + ". " +
				exit.Why()
		case exit.Crashed:
			said = kind + " started at " + started + " crashed. Its output is in crash.log"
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
		if exit.Pressure != "" {
			event = event.Str("host_memory_pressure", exit.Pressure)
		}
		if m := exit.Memory; m != nil {
			event = event.Time("last_sampled", m.At).Int64("last_resident", m.Resident).Int64("last_mem_total", m.Total).
				Int64("last_mem_available", m.Available).Int64("last_swap_used", m.Swap)
			said += ". " + m.Words()
		}
		event.Msg(said)
		if l.tell != nil {
			l.tell(said + ".")
		}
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
