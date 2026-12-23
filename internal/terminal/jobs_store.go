package terminal

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Retention period and per-profile file limit for saved process receipts.
	receiptAge = 7 * 24 * time.Hour
	receiptMax = 64
)

// receipt persists a finished job's output and exit state for session resumption.
type receipt struct {
	ID      string `json:"id"`
	Command string `json:"command"`
	Cwd     string `json:"cwd,omitempty"`
	Session string `json:"session"`
	// Conversation the owning session belonged to (the parent session of a subagent), whose sessions may read the result too.
	Root     string    `json:"conversation,omitempty"`
	Started  time.Time `json:"started_at"`
	Ended    time.Time `json:"exited_at"`
	ExitCode *int      `json:"exit_code"`
	Reason   string    `json:"completion_reason"`
	Source   string    `json:"termination_source,omitempty"`
	Notify   bool      `json:"notify_on_complete,omitempty"`
	Output   string    `json:"output"`
}

var receiptName = lazyRegexp(`^proc_\w+$`)

func receiptsDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "process-results")
}

// saveReceipt writes a redacted receipt JSON file for j. A hosted profile's job records stay off this computer, and a deleted profile's
// folder is never recreated for one.
func (r *Jobs) saveReceipt(j *Job) {
	if _, hosted := Hosted(j.Config); j.Config == nil || hosted || j.sandbox != "" || !profileLive(j.Config) {
		return
	}
	j.mu.Lock()
	// The caller holds r.mu, which guards the owner fields, and keeps the job tracked until its receipt is written, so a parent never sees
	// the completion before the result is durable.
	record := receipt{ID: j.ID, Command: RedactCommand(j.Config, j.Command, true), Cwd: j.Cwd, Session: j.Session, Root: j.root, Started: j.StartedAt,
		Ended: j.exitedAt, ExitCode: j.code, Reason: j.reason, Source: j.source, Notify: j.notify, Output: safetext.StripANSI(j.output)}
	j.mu.Unlock()
	record.Output = Redact(j.Config, record.Output, j.Command, true)
	dir := receiptsDir(j.Config)
	data, err := json.Marshal(record)
	if err == nil {
		if err = os.MkdirAll(dir, 0o700); err == nil {
			err = fsx.Write(filepath.Join(dir, j.ID+".json"), data, 0o600)
		}
	}
	if err != nil {
		log.Warn().Err(err).Msgf("Failed to save completed process receipt %s", j.ID)
		return
	}
	receiptPaths(dir)
}

// receiptPaths returns retained receipt paths newest-first, pruning expired and excess files.
func receiptPaths(dir string) []string {
	type kept struct {
		modified time.Time
		path     string
	}
	var receipts []kept
	matches, _ := filepath.Glob(filepath.Join(dir, "proc_*.json"))
	for _, path := range matches {
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if time.Since(st.ModTime()) > receiptAge {
			os.Remove(path)
			continue
		}
		receipts = append(receipts, kept{st.ModTime(), path})
	}
	slices.SortFunc(receipts, func(a, b kept) int {
		if c := b.modified.Compare(a.modified); c != 0 {
			return c
		}
		return strings.Compare(filepath.Base(b.path), filepath.Base(a.path))
	})
	var out []string
	for i, receipt := range receipts {
		if i >= receiptMax {
			os.Remove(receipt.path)
			continue
		}
		out = append(out, receipt.path)
	}
	return out
}

// receiptList loads saved receipts matching id prefix that belong to session, newest first: its own and, when it is the newest
// continuation of a compression chain, those of the chain's earlier sessions. A hosted profile reads and prunes none here.
func (r *Jobs) receiptList(cfg *config.Config, session, prefix string) []*Job {
	if _, hosted := Hosted(cfg); session == "" || hosted {
		return nil
	}
	// A result belongs to whoever may act on its process: the session that started it, another session of its conversation, or the newest
	// continuation of either after compression.
	a := r.accessFor(cfg, session)
	owns := func(record receipt) bool {
		return record.Session != "" && a.allows(record.Session, record.Root)
	}
	var jobs []*Job
	named := receiptName()
	for _, path := range receiptPaths(receiptsDir(cfg)) {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if !strings.HasPrefix(id, prefix) || !named.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var record receipt
		if err := json.Unmarshal(data, &record); err != nil || record.ID != id || !owns(record) {
			continue
		}
		j := newJob(id, record.Command, cfg.Profile())
		j.Cwd, j.Session, j.root, j.Config, j.StartedAt = record.Cwd, record.Session, record.Root, cfg, record.Started
		j.exited, j.exitedAt, j.code, j.reason, j.source = true, record.Ended, record.ExitCode, record.Reason, record.Source
		j.notify, j.output, j.total = record.Notify, record.Output, utf8.RuneCountInString(record.Output)
		j.completed.set()
		jobs = append(jobs, j)
	}
	return jobs
}

func (r *Jobs) receipts(cfg *config.Config, session, prefix string) map[string]*Job {
	out := map[string]*Job{}
	for _, j := range r.receiptList(cfg, session, prefix) {
		out[j.ID] = j
	}
	return out
}

// checkpointEntry persists a running job's metadata for recovery across restarts.
type checkpointEntry struct {
	ID        string    `json:"session_id"`
	Command   string    `json:"command"`
	Pid       int       `json:"pid"`
	Host      bool      `json:"host_pid"`
	Start     int64     `json:"host_start_time,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	Started   time.Time `json:"started_at"`
	Session   string    `json:"session"`
	Notify    bool      `json:"notify_on_complete,omitempty"`
	Chars     int       `json:"completion_output_chars,omitempty"`
	Patterns  []string  `json:"watch_patterns,omitempty"`
	Heartbeat int       `json:"heartbeat_seconds,omitempty"`
	Persist   bool      `json:"persist_on_release,omitempty"`
	Unit      string    `json:"systemd_unit,omitempty"`
	// Conversation the owning session belonged to, and the output log the process writes to, if any.
	Root string `json:"conversation,omitempty"`
	Log  string `json:"output_log,omitempty"`
	// Tool call that started the process, which the Exiters hear of when it ends, in this process or a later one, and whether they
	// already heard of its end.
	Call string `json:"tool_call,omitempty"`
	Told bool   `json:"exit_told,omitempty"`
	// Session that originally started the process, preserved when a subagent transfers it to its parent.
	Origin string `json:"origin_session,omitempty"`
}

// checkpointsDir returns the profile directory storing per-process job checkpoints.
func checkpointsDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "jobs")
}

// checkpointPath returns the checkpoint file path for process key.
func checkpointPath(cfg *config.Config, key string) string {
	return filepath.Join(checkpointsDir(cfg), key+".json")
}

// checkpoint writes this process's active jobs for cfg's profile to its own checkpoint file; no-op without a process record.
func (r *Jobs) checkpoint(cfg *config.Config) {
	if _, hosted := Hosted(cfg); cfg == nil || hosted {
		return
	}
	key := self.Load().Key()
	if key == "" {
		return
	}
	r.saving.Lock()
	defer r.saving.Unlock()
	var entries []checkpointEntry
	r.mu.Lock()
	for _, j := range ordered(r.running, func(j *Job) int64 { return j.runSeq }) {
		// A hosted agent's process is not this computer's to persist: its record stays in memory.
		if j.Config == nil || j.Config.Profile() != cfg.Profile() || j.sandbox != "" {
			continue
		}
		j.mu.Lock()
		if !j.exited {
			// Recovery shows the command and never runs it again, so masking its inline credentials loses nothing.
			entries = append(entries, checkpointEntry{ID: j.ID, Command: RedactCommand(j.Config, j.Command, true), Pid: j.Pid, Host: j.hostPid,
				Start: j.start, Cwd: j.Cwd,
				Started: j.StartedAt, Session: j.Session, Notify: j.notify, Chars: j.completionChars, Patterns: j.patterns,
				Heartbeat: j.heartbeat, Persist: j.Persist, Unit: j.unit, Root: j.root, Log: j.outputLog, Call: j.Call,
				Origin: j.origin})
		}
		j.mu.Unlock()
	}
	entries = append(entries, r.unresolved[cfg.Profile()]...)
	r.mu.Unlock()
	path := checkpointPath(cfg, key)
	if len(entries) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Debug().Err(err).Msg("Failed to remove empty checkpoint file")
		}
		return
	}
	if !profileLive(cfg) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Debug().Err(err).Msg("Failed to write checkpoint file")
		return
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("Failed to write checkpoint file")
	}
}

// Outlive enables job persistence across shutdowns and recovers detached jobs left by exited processes.
func (t *Terminal) Outlive() {
	t.Jobs.outlive = true
	t.sweepScopes()
	entries, err := os.ReadDir(filepath.Dir(t.config.ProfileDir("default")))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && config.Named(entry.Name()) {
			t.Jobs.recover(t.config.In(entry.Name()))
		}
	}
}

// recover adopts jobs from checkpoints of exited processes under file locks to avoid races.
func (r *Jobs) recover(cfg *config.Config) {
	files, err := filepath.Glob(filepath.Join(checkpointsDir(cfg), "*.json"))
	if err != nil {
		return
	}
	mine := self.Load().Key()
	for _, path := range files {
		key := strings.TrimSuffix(filepath.Base(path), ".json")
		if key == mine || running.Live(r.t.config.Dir(), key) {
			continue
		}
		r.adopt(cfg, path)
	}
	r.checkpoint(cfg)
}

// adopt loads a gone process's checkpoint, recovers live host PIDs, and removes the checkpoint.
func (r *Jobs) adopt(cfg *config.Config, path string) {
	unlock, err := fsx.Lock(context.Background(), path+".lock", 10*time.Second)
	if err != nil {
		return
	}
	defer func() {
		unlock()
		os.Remove(path + ".lock")
	}()
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var entries []checkpointEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Unreadable process checkpoint; skipping recovery of its background processes")
		return
	}
	var unresolved []checkpointEntry
	for _, entry := range entries {
		if entry.Pid == 0 || entry.ID == "" {
			continue
		}
		r.mu.Lock()
		_, tracked := r.running[entry.ID]
		r.mu.Unlock()
		if tracked {
			continue
		}
		command := cmp.Or(entry.Command, "unknown")
		if !entry.Host {
			log.Info().Msgf("Skipping recovery for non-host process: %s (pid=%d, scope=sandbox)", strs.Head(command, 60), entry.Pid)
			continue
		}
		// A job's output log and recorded exit outlive both its spawner and its PID, so its log reader decides the outcome; a recycled
		// PID is never signalled, since the reader only reads.
		logPath := adoptable(cfg, entry.Log)
		standing := fate(entry.Pid, entry.Start)
		if logPath != "" {
			standing = "running"
		}
		switch standing {
		case "reused":
			log.Info().Msgf("Skipping recovery for session %s: pid %d is alive with a mismatched start time (PID reused); neither adopting nor signaling.", entry.ID, entry.Pid)
			// The process exited while icebath was not running, so notify Exiters on recovery.
			r.ended(cfg, entry.Session, entry.Call)
			continue
		case "gone":
			// Scope-retained entries reappear on restart until the scope stops, notifying Exiters only once.
			if !entry.Told {
				r.ended(cfg, entry.Session, entry.Call)
				entry.Told = true
			}
			if entry.Unit != "" && !stopUnit(entry.Unit) {
				log.Warn().Msgf("Failed to stop persisted scope %s for dead wrapper pid %d; retaining checkpoint entry for next startup", entry.Unit, entry.Pid)
				unresolved = append(unresolved, entry)
			}
			continue
		}
		j := newJob(entry.ID, command, cfg.Profile())
		j.Pid, j.hostPid, j.start, j.Cwd, j.StartedAt, j.unit = entry.Pid, true, entry.Start, entry.Cwd, entry.Started, entry.Unit
		j.Session, j.Config, j.Detached, j.Persist, j.root, j.Call = entry.Session, cfg, true, entry.Persist, entry.Root, entry.Call
		j.origin = cmp.Or(entry.Origin, entry.Session)
		j.notify, j.completionChars, j.patterns, j.heartbeat = entry.Notify, entry.Chars, entry.Patterns, entry.Heartbeat
		if j.StartedAt.IsZero() {
			j.StartedAt = time.Now()
		}
		log.Info().Msgf("Recovered detached process: %s (pid=%d)", strs.Head(command, 60), entry.Pid)
		if logPath != "" {
			// Tail the log from its start: the startup marker in it drops the shell's startup noise again.
			j.outputLog, j.marker = logPath, startPrefix+j.ID+"__"
			r.track(j, func() { r.tailLog(j) })
			if j.heartbeat > 0 {
				// The log keeps the job's output flowing, so its heartbeat resumes too.
				r.Heartbeat(j, j.heartbeat)
			}
			continue
		}
		r.mu.Lock()
		r.insertRunning(j)
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.unresolved[cfg.Profile()] = append(r.unresolved[cfg.Profile()], unresolved...)
	r.mu.Unlock()
	// Persist adopted jobs in this process's checkpoint before removing the old checkpoint.
	r.checkpoint(cfg)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Debug().Err(err).Msg("Failed to remove old checkpoint file")
	}
}
