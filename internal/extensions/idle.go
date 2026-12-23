package extensions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Idle task limits: the shortest interval, the default idle delay, the longest run, the kept summary and error, and the state folder name.
const (
	IdleLeast    = time.Hour
	idleDelay    = 2 * time.Hour
	idleRunLimit = 30 * time.Minute
	idleSummary  = 2000
	idleFault    = 500
	idleFolder   = "idle-tasks"
)

// Idle task statuses recorded after a run.
const (
	idleOK     = "ok"
	idleError  = "error"
	idleSeeded = "seeded"
)

// idleName is the shape of an idle task name.
var idleName = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// IdleState is the recorded state of one idle task.
type IdleState struct {
	Extension, Task, About string
	// Registered is true while the extension that declared the task is running.
	Registered bool
	Paused     bool
	Last       time.Time
	Runs       int
	// Status is ok, error, or seeded (first seen, waiting one interval).
	Status, Summary, Error string
	// Took is the last run's duration in seconds.
	Took float64
	// Next is when the task is due again, zero when unknown.
	Next time.Time
}

// idleRecord is the file form of an idle task's state.
type idleRecord struct {
	Extension string     `json:"extension"`
	Task      string     `json:"task"`
	Last      *time.Time `json:"last,omitempty"`
	Runs      int        `json:"runs"`
	Paused    bool       `json:"paused"`
	Status    string     `json:"status,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Error     string     `json:"error,omitempty"`
	Took      float64    `json:"took,omitempty"`
	// Interval in seconds the task last ran under, for the next due time of a task whose extension is not running.
	Every float64 `json:"every,omitempty"`
}

// idleFile returns the state file of task for e.
func idleFile(cfg *config.Config, e *Extension, task string) string {
	return filepath.Join(e.DataDir(cfg), idleFolder, task+".json")
}

// state converts a record into its reported form.
func (r idleRecord) state(about string, registered bool) IdleState {
	out := IdleState{Extension: r.Extension, Task: r.Task, About: about, Registered: registered, Paused: r.Paused, Runs: r.Runs,
		Status: r.Status, Summary: r.Summary, Error: r.Error, Took: r.Took}
	if r.Last != nil {
		out.Last = *r.Last
		if r.Every > 0 {
			out.Next = r.Last.Add(time.Duration(r.Every * float64(time.Second)))
		}
	}
	return out
}

// idleSpec is an idle task a running extension registered.
type idleSpec struct {
	guest *Guest
	name  string
	about string
	every time.Duration
	idle  time.Duration
	now   bool
}

// idleSpecs returns the idle tasks guest registered, with intervals floored and idle delays defaulted.
func idleSpecs(guest *Guest) []idleSpec {
	var out []idleSpec
	namePattern := idleName()
	for _, item := range Specs[protocolv1.IdleTask](guest) {
		if !namePattern.MatchString(item.Key) {
			continue
		}
		spec := idleSpec{guest: guest, name: item.Key, about: item.Spec.GetAbout(), every: max(item.Spec.GetEvery().AsDuration(), IdleLeast),
			idle: idleDelay, now: item.Spec.GetImmediate()}
		if item.Spec.GetIdle() != nil {
			spec.idle = max(item.Spec.GetIdle().AsDuration(), 0)
		}
		out = append(out, spec)
	}
	return out
}

// IdleTasks returns the idle task states of cfg's installed extensions (only extension's when set): every task that has run or been seeded,
// and every task a running extension registered.
func (h *Extensions) IdleTasks(cfg *config.Config, extension string) []IdleState {
	registered := map[[2]string]idleSpec{}
	for _, guest := range h.Running(cfg.Profile()) {
		for _, spec := range idleSpecs(guest) {
			registered[[2]string{guest.extension.Name, spec.name}] = spec
		}
	}
	var out []IdleState
	namePattern := idleName()
	for _, e := range h.Installed(cfg) {
		if extension != "" && e.Name != extension {
			continue
		}
		seen := map[string]bool{}
		paths, _ := filepath.Glob(filepath.Join(e.DataDir(cfg), idleFolder, "*.json"))
		slices.Sort(paths)
		for _, path := range paths {
			task := strings.TrimSuffix(filepath.Base(path), ".json")
			record, err := fsx.ReadJSON[idleRecord](path)
			if err != nil || !namePattern.MatchString(task) {
				continue
			}
			record.Extension, record.Task = e.Name, task
			spec, live := registered[[2]string{e.Name, task}]
			seen[task] = true
			out = append(out, record.state(spec.about, live))
		}
		for key, spec := range registered {
			if key[0] == e.Name && !seen[key[1]] {
				out = append(out, IdleState{Extension: e.Name, Task: key[1], About: spec.about, Registered: true})
			}
		}
	}
	slices.SortFunc(out, func(a, b IdleState) int {
		return cmp.Or(cmp.Compare(a.Extension, b.Extension), cmp.Compare(a.Task, b.Task))
	})
	return out
}

// PauseIdleTask pauses or resumes one idle task of an installed extension.
func (h *Extensions) PauseIdleTask(cfg *config.Config, extension, task string, paused bool) (IdleState, error) {
	e, ok := h.Extension(cfg, extension)
	if !ok {
		return IdleState{}, fmt.Errorf("Extension %s is not installed in this profile.", extension)
	}
	known := slices.ContainsFunc(h.IdleTasks(cfg, e.Name), func(state IdleState) bool { return state.Task == task })
	if !known || !idleName().MatchString(task) {
		return IdleState{}, fmt.Errorf("%s has no idle task named %s. Run /extensions idle %s to list its tasks.", e.Title(), task, e.Name)
	}
	var kept idleRecord
	err := fsx.UpdateJSON(idleFile(cfg, e, task), 0o600, func(record *idleRecord) error {
		record.Extension, record.Task, record.Paused = e.Name, task, paused
		kept = *record
		return nil
	})
	if err != nil {
		return IdleState{}, err
	}
	for _, state := range h.IdleTasks(cfg, e.Name) {
		if state.Task == task {
			return state, nil
		}
	}
	return kept.state("", false), nil
}

// idleRuns tracks the idle task runs this process started, so a run that outlasts its claim is never doubled.
type idleRuns struct {
	mu      sync.Mutex
	running map[string]bool
}

// RunIdleTasks starts every idle task of cfg's running extensions that is due after the profile has been idle for idle, each in the
// background, and returns at once. A task runs when the profile has been idle at least its idle delay, it is not paused, its interval has
// passed since its last run (a first sighting records the time and waits one interval, unless the task asks to run immediately), and no
// other run of it holds its claim, in this process or another. ctx bounds the runs: once it is done no run starts, and a run still going
// when it ends records nothing, so the task runs again later.
func (h *Extensions) RunIdleTasks(ctx context.Context, cfg *config.Config, idle time.Duration) {
	now := time.Now()
	for _, guest := range h.Guests(cfg) {
		for _, spec := range idleSpecs(guest) {
			if ctx.Err() != nil {
				return
			}
			if idle >= spec.idle {
				h.idleRun(ctx, cfg, spec, idle, now)
			}
		}
	}
}

// idleRun starts spec in the background when it is due and its claim is free.
func (h *Extensions) idleRun(ctx context.Context, cfg *config.Config, spec idleSpec, idle time.Duration, now time.Time) {
	if h.ctx.Err() != nil {
		return
	}
	e := spec.guest.extension
	path := idleFile(cfg, e, spec.name)
	record, err := fsx.ReadJSON[idleRecord](path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Debug().Str("extension", e.Name).Str("task", spec.name).Err(err).Msg("Unreadable idle task state")
	}
	switch {
	case record.Paused:
		return
	case record.Last == nil && !spec.now:
		// The first sighting records the time and waits one interval.
		fsx.UpdateJSON(path, 0o600, func(fresh *idleRecord) error {
			if fresh.Last == nil {
				fresh.Extension, fresh.Task, fresh.Last, fresh.Status = e.Name, spec.name, &now, idleSeeded
				fresh.Summary, fresh.Every = "Deferred first run: runs after one interval.", spec.every.Seconds()
			}
			return nil
		})
		return
	case record.Last != nil && now.Sub(*record.Last) < spec.every:
		return
	}
	key := cfg.Profile() + "\x00" + e.Name + "\x00" + spec.name
	h.idle.mu.Lock()
	if h.idle.running[key] {
		h.idle.mu.Unlock()
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.idle.mu.Unlock()
		return
	}
	release, free, err := fsx.TryLock(strings.TrimSuffix(path, ".json") + ".lock")
	if err != nil || !free {
		h.idle.mu.Unlock()
		return
	}
	// Another process may have run the task between the read above and the claim, so the record is read again under the claim.
	if record, err = fsx.ReadJSON[idleRecord](path); err != nil && !errors.Is(err, os.ErrNotExist) || record.Paused ||
		record.Last != nil && now.Sub(*record.Last) < spec.every {
		release()
		h.idle.mu.Unlock()
		return
	}
	if h.idle.running == nil {
		h.idle.running = map[string]bool{}
	}
	h.idle.running[key] = true
	h.idle.mu.Unlock()
	var last int64
	if record.Last != nil {
		last = record.Last.Unix()
	}
	run := &protocolv1.IdleTaskRun{Name: spec.name, IdleSeconds: idle.Seconds(), Last: last, Runs: int32(record.Runs)}
	h.Go(func() {
		defer func() {
			release()
			h.idle.mu.Lock()
			delete(h.idle.running, key)
			h.idle.mu.Unlock()
		}()
		started := time.Now()
		var done protocolv1.IdleTaskDone
		err := spec.guest.Ask(ctx, KindOf(&protocolv1.IdleTask{}), spec.name, run, &done, idleRunLimit)
		if ctx.Err() != nil {
			log.Info().Str("extension", e.Name).Str("task", spec.name).Msg("Idle task run abandoned at shutdown, not recorded")
			return
		}
		status, summary, fault := idleOK, strings.TrimSpace(done.GetSummary()), ""
		if utf8.RuneCountInString(summary) > idleSummary {
			summary = string([]rune(summary)[:idleSummary])
		}
		if err != nil {
			status, summary, fault = idleError, "", err.Error()
			if utf8.RuneCountInString(fault) > idleFault {
				fault = string([]rune(fault)[:idleFault])
			}
			log.Warn().Str("extension", e.Name).Str("task", spec.name).Err(err).Msg("Extension idle task failed")
		}
		fsx.UpdateJSON(path, 0o600, func(fresh *idleRecord) error {
			fresh.Extension, fresh.Task, fresh.Last, fresh.Runs = e.Name, spec.name, &now, fresh.Runs+1
			fresh.Status, fresh.Summary, fresh.Error, fresh.Took, fresh.Every = status, summary, fault, time.Since(started).Seconds(),
				spec.every.Seconds()
			return nil
		})
		log.Info().Str("extension", e.Name).Str("task", spec.name).Str("status", status).Msg("Extension idle task ran")
	})
}

// Context returns the host's lifetime context, done when the host closes.
func (h *Extensions) Context() context.Context { return h.ctx }
