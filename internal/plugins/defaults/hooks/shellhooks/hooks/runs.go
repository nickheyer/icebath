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

// File of the profile's folder that keeps the last run and failure of every shell hook and hook folder
const RunsFile = "shell-hook-runs.json"

const (
	// How long the runs of a profile wait in memory before they are kept, so a hook on every piece of a reply writes no file each time
	keepEvery = 5 * time.Second
	// Times in a row a hook ran out of time after which it keeps timing out
	Late = 3
)

// How a run of a hook ended
const (
	RanWell = "ok"
	// It could not start, or ended with a failure
	RanFailed = "failed"
	RanLate   = "timed_out"
)

// The last run and the last failure of one hook
type Ran struct {
	At   time.Time     `json:"at"`
	Took time.Duration `json:"took"`
	// RanWell, RanFailed or RanLate
	Outcome string `json:"outcome"`
	// When it last failed or ran out of time, and why, in a line. Empty while it never did
	FailedAt time.Time `json:"failed_at,omitzero"`
	Failure  string    `json:"failure,omitempty"`
	// Runs up to the last that failed, and that ran out of time, each in a row
	Failures int `json:"failures,omitempty"`
	Lates    int `json:"lates,omitempty"`
	// Runs so far
	Runs int `json:"runs"`
}

// Key of the runs of a hook of the settings
func HookKey(spec Spec) string {
	return "hook " + spec.Event + " " + spec.Written
}

// Key of the runs of a hook folder
func FolderKey(dir string) string {
	return "folder " + dir
}

// The runs of the hooks of every profile this process ran: those of each file kept in memory and kept on disk a while after they changed
type book struct {
	mu    sync.Mutex
	pages map[string]*page
}

// The runs of one profile's file, those changed since they were last kept, and the wait before they are
type page struct {
	path    string
	runs    map[string]Ran
	changed map[string]bool
	timer   *time.Timer
}

func newBook() *book {
	return &book{pages: map[string]*page{}}
}

// File the runs of the profile's hooks are kept in
func runsFile(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), RunsFile)
}

// The runs a file keeps, none for one that is not there or does not read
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

// How a run ended, and what went wrong in a line: it could not start, ran out of time, or ended with an exit code other than 0 or, on a point
// a hook can block, the exit code that blocks
func outcome(run *Run, timeout int, blocking bool) (string, string) {
	switch {
	case run.Error != "":
		return RanFailed, run.Error
	case run.TimedOut:
		return RanLate, "It did not finish within " + strs.Span(time.Duration(timeout)*time.Second) + "."
	case run.Code != nil && *run.Code != 0 && !(blocking && *run.Code == BlockExit):
		said := fmt.Sprintf("It ended with exit code %d.", *run.Code)
		if stderr := strings.TrimSpace(run.Stderr); stderr != "" {
			said += " " + strs.Line(strs.Head(stderr, stderrLimit))
		}
		return RanFailed, said
	}
	return RanWell, ""
}

// Notes a run of the hook of the key on the profile's book, kept on disk a while after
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

// Keeps the runs of the page that changed, laid over those the file holds, which another process may have written since, under the lock of
// the file. The runs the file holds of other hooks are taken into the page. A profile whose folder is gone gets no file made again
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
	// What could not be kept is kept at the next change
	again := func(err error) {
		log.Warn().Err(err).Msg("The runs of the shell hooks could not be kept")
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

// Keeps every run not kept yet, as icebath exits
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

// The last run and failure of every hook of the profile: those the file keeps, with those of this process not kept yet over them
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
