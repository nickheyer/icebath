package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// RunsFile is the profile filename that stores recent hook run outcomes.
const RunsFile = "shell-hook-runs.json"

const (
	// keepEvery debounces disk writes for hook run records.
	keepEvery = 5 * time.Second
	// Late is the consecutive timeout threshold for flagging a hook as repeatedly timing out.
	Late = 3
)

// Hook run outcome values.
const (
	RanWell = "ok"
	// Command failed to start or exited with a non-zero status.
	RanFailed = "failed"
	RanLate   = "timed_out"
)

// Ran records the latest execution and failure metadata for a hook.
type Ran struct {
	At   time.Time     `json:"at"`
	Took time.Duration `json:"took"`
	// RanWell, RanFailed, or RanLate.
	Outcome string `json:"outcome"`
	// Timestamp and single-line summary of the most recent failure or timeout.
	FailedAt time.Time `json:"failed_at,omitzero"`
	Failure  string    `json:"failure,omitempty"`
	// Consecutive failures and timeouts up to the latest run.
	Failures int `json:"failures,omitempty"`
	Lates    int `json:"lates,omitempty"`
	// Total execution count.
	Runs int `json:"runs"`
}

// HookKey returns the run-history key for a configured shell hook.
func HookKey(spec Spec) string {
	return "hook " + spec.Event + " " + spec.Written
}

// FolderKey returns the run-history key for a hook folder.
func FolderKey(dir string) string {
	return "folder " + dir
}

// book buffers hook run records in memory per profile and flushes them to disk periodically.
type book struct {
	mu    sync.Mutex
	pages map[string]*page
}

// page stores in-memory run records and pending writes for one profile file.
type page struct {
	path    string
	runs    map[string]Ran
	changed map[string]bool
	timer   *time.Timer
}

func newBook() *book {
	return &book{pages: map[string]*page{}}
}

// runsFile returns the path to the profile hook runs file.
func runsFile(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), RunsFile)
}

// readRuns loads hook run records from path, returning an empty map if missing or invalid.
func readRuns(path string) map[string]Ran {
	out := map[string]Ran{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return map[string]Ran{}
	}
	return out
}

// outcome classifies a run as RanWell, RanFailed, or RanLate and formats a one-line error summary.
func outcome(run *Run, timeout int, blocking bool) (string, string) {
	switch {
	case run.Error != "":
		return RanFailed, run.Error
	case run.TimedOut:
		return RanLate, "Timed out after " + strs.Span(time.Duration(timeout)*time.Second) + "."
	case run.Code != nil && *run.Code != 0 && !(blocking && *run.Code == BlockExit):
		said := fmt.Sprintf("Exited with code %d.", *run.Code)
		if stderr := strings.TrimSpace(run.Stderr); stderr != "" {
			said += " " + strs.Line(stderr)
		}
		return RanFailed, said
	}
	return RanWell, ""
}

// ran records a hook execution in memory and schedules a debounced flush to disk.
func (r *Registrant) ran(cfg *config.Config, key string, run *Run, timeout int, blocking bool) {
	if run == nil {
		return
	}
	result, problem := outcome(run, timeout, blocking)
	b := r.book
	b.mu.Lock()
	defer b.mu.Unlock()
	path := runsFile(cfg)
	p := b.pages[path]
	if p == nil {
		p = &page{path: path, runs: readRuns(path), changed: map[string]bool{}}
		b.pages[path] = p
	}
	entry := p.runs[key]
	entry.At, entry.Took, entry.Outcome = time.Now(), run.Took, result
	entry.Runs++
	switch result {
	case RanWell:
		entry.Failures, entry.Lates = 0, 0
	case RanLate:
		entry.Lates++
		entry.Failures++
		entry.FailedAt, entry.Failure = entry.At, problem
	default:
		entry.Lates = 0
		entry.Failures++
		entry.FailedAt, entry.Failure = entry.At, problem
	}
	p.runs[key] = entry
	p.changed[key] = true
	if p.timer == nil {
		profile := cfg.ProfileDir(cfg.Profile())
		p.timer = time.AfterFunc(keepEvery, func() { b.keep(p, profile) })
	}
}

// keep merges dirty run records into the runs file under a file lock if the profile directory exists.
func (b *book) keep(p *page, profile string) {
	b.mu.Lock()
	p.timer = nil
	changed := maps.Clone(p.changed)
	runs := maps.Clone(p.runs)
	clear(p.changed)
	b.mu.Unlock()
	if len(changed) == 0 || !fsx.IsDir(profile) {
		return
	}
	// Re-mark failed writes so the next update retries them.
	again := func(err error) {
		log.Warn().Err(err).Msg("Failed to save shell hook run record")
		b.mu.Lock()
		for key := range changed {
			p.changed[key] = true
		}
		b.mu.Unlock()
	}
	release, err := fsx.Lock(context.Background(), p.path+".lock", 5*time.Second)
	if err != nil {
		again(err)
		return
	}
	defer release()
	held := readRuns(p.path)
	for key := range changed {
		if theirs, ok := held[key]; !ok || !theirs.At.After(runs[key].At) {
			held[key] = runs[key]
		}
	}
	data, err := json.MarshalIndent(held, "", "  ")
	if err == nil {
		err = fsx.Write(p.path, data, 0o600)
	}
	if err != nil {
		again(err)
		return
	}
	b.mu.Lock()
	for key, entry := range held {
		if !p.changed[key] {
			p.runs[key] = entry
		}
	}
	b.mu.Unlock()
}

// evict stops any pending debounce timer and removes the cached run page for path, optionally flushing pending changes first.
func (b *book) evict(path string, flush bool) {
	b.mu.Lock()
	p := b.pages[path]
	delete(b.pages, path)
	var dirty bool
	if p != nil {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		dirty = flush && len(p.changed) > 0
	}
	b.mu.Unlock()
	if dirty {
		b.keep(p, filepath.Dir(p.path))
	}
}

// close flushes all pending hook run records to disk on shutdown.
func (b *book) close() error {
	b.mu.Lock()
	var due []*page
	for _, p := range b.pages {
		if p.timer != nil {
			p.timer.Stop()
		}
		if len(p.changed) > 0 {
			due = append(due, p)
		}
	}
	b.mu.Unlock()
	for _, p := range due {
		b.keep(p, filepath.Dir(p.path))
	}
	return nil
}

// Runs returns the latest run records for the active profile, combining disk and unsaved in-memory entries.
func (r *Registrant) Runs(cfg *config.Config) map[string]Ran {
	path := runsFile(cfg)
	out := readRuns(path)
	r.book.mu.Lock()
	defer r.book.mu.Unlock()
	if p := r.book.pages[path]; p != nil {
		for key := range p.changed {
			out[key] = p.runs[key]
		}
	}
	return out
}
