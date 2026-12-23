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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// saving serializes runs file writes with page moves so no write lands at a path its page has left. It is taken before mu.
	saving sync.Mutex
	mu     sync.Mutex
	pages  map[string]*page
	// told is called with the profile of a page after its debounced records were written, or nil when nobody listens.
	told func(profile string)
}

// page stores in-memory run records and pending writes for one profile file.
type page struct {
	path string
	// Profile whose runs file the page holds, as the last record named it.
	profile string
	runs    map[string]Ran
	changed map[string]bool
	// moved lists old and new profile hook folder roots, in order, whose folder keys the runs file still holds under the old root.
	moved [][2]string
	timer *time.Timer
}

// dirty reports whether p holds run records or folder root moves not yet written to its runs file.
func (p *page) dirty() bool {
	return len(p.changed) > 0 || len(p.moved) > 0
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
	p.profile = cfg.Profile()
	if p.timer == nil {
		p.timer = time.AfterFunc(keepEvery, func() {
			b.keep(p)
			b.mu.Lock()
			told, profile := b.told, p.profile
			b.mu.Unlock()
			if told != nil {
				told(profile)
			}
		})
	}
}

// keep writes p's pending folder root moves and dirty run records to its runs file.
func (b *book) keep(p *page) {
	b.saving.Lock()
	defer b.saving.Unlock()
	b.store(p)
}

// store rewrites folder keys for p's pending root moves and merges its dirty run records into the runs file under a file lock if the
// profile directory exists. Failed writes stay pending so the next update, flush, or shutdown retries them. The caller holds b.saving.
func (b *book) store(p *page) {
	b.mu.Lock()
	p.timer = nil
	path := p.path
	changed := maps.Clone(p.changed)
	runs := maps.Clone(p.runs)
	moved := p.moved
	clear(p.changed)
	p.moved = nil
	b.mu.Unlock()
	if len(changed) == 0 && len(moved) == 0 || !fsx.IsDir(filepath.Dir(path)) {
		return
	}
	// Re-mark failed writes so the next update retries them.
	again := func(err error) {
		log.Warn().Err(err).Msg("Failed to save shell hook run record")
		b.mu.Lock()
		for key := range changed {
			p.changed[key] = true
		}
		p.moved = append(moved, p.moved...)
		b.mu.Unlock()
	}
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		again(err)
		return
	}
	defer release()
	held := readRuns(path)
	rewrote := false
	for _, roots := range moved {
		rewrote = rerootRuns(held, nil, roots[0], roots[1]) || rewrote
	}
	for key := range changed {
		if theirs, ok := held[key]; !ok || !theirs.At.After(runs[key].At) {
			held[key] = runs[key]
		}
	}
	if !rewrote && len(changed) == 0 {
		return
	}
	data, err := json.MarshalIndent(held, "", "  ")
	if err == nil {
		err = fsx.Write(path, data, 0o600)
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

// evict stops any pending debounce timer and removes the cached run page for path, optionally flushing pending changes first. A page
// whose flush fails stays cached so a later update, flush, or shutdown retries it.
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
		dirty = flush && p.dirty()
	}
	b.mu.Unlock()
	if !dirty {
		return
	}
	b.keep(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !p.dirty() {
		return
	}
	if q := b.pages[path]; q != nil {
		absorb(q, p)
		return
	}
	b.pages[path] = p
}

// absorb carries p's pending folder root moves and dirty run records into q, which pages the same runs file, and leaves p with nothing
// pending. A dirty record replaces q's unless q holds a newer unsaved one. The caller holds b.mu.
func absorb(q, p *page) {
	for _, roots := range p.moved {
		rerootRuns(q.runs, q.changed, roots[0], roots[1])
	}
	q.moved = append(p.moved, q.moved...)
	for key := range p.changed {
		entry := p.runs[key]
		if cur, ok := q.runs[key]; !ok || !q.changed[key] || !cur.At.After(entry.At) {
			q.runs[key] = entry
			q.changed[key] = true
		}
	}
	clear(p.changed)
	p.moved = nil
}

// move re-homes the run page buffered for from at to and rewrites hook folder keys under oldRoot to point under newRoot, in memory
// and in the runs file at to, which holds the profile's records once its directory has been renamed. The rewrite goes through the same
// locked merge as every other save, and a failed one stays pending on the page at to so a later update, flush, or shutdown retries it.
func (b *book) move(from, to, oldRoot, newRoot string) {
	b.saving.Lock()
	defer b.saving.Unlock()
	loaded := readRuns(to)
	b.mu.Lock()
	p := b.pages[from]
	delete(b.pages, from)
	if p != nil {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		p.path = to
		rerootRuns(p.runs, p.changed, oldRoot, newRoot)
		p.moved = append(p.moved, [2]string{oldRoot, newRoot})
	}
	q := b.pages[to]
	switch {
	case q != nil && p != nil:
		absorb(q, p)
	case q != nil:
		rerootRuns(q.runs, q.changed, oldRoot, newRoot)
		q.moved = append(q.moved, [2]string{oldRoot, newRoot})
	case p != nil:
		q = p
		b.pages[to] = q
	case rerootRuns(loaded, nil, oldRoot, newRoot):
		q = &page{path: to, runs: loaded, changed: map[string]bool{}, moved: [][2]string{{oldRoot, newRoot}}}
		b.pages[to] = q
	default:
		b.mu.Unlock()
		return
	}
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	b.mu.Unlock()
	b.store(q)
}

// rerootRuns rewrites folder run-history keys inside oldRoot to point inside newRoot and reports whether any key moved. A record already
// held under the rewritten key stays when it is newer than the moved one.
func rerootRuns(runs map[string]Ran, changed map[string]bool, oldRoot, newRoot string) bool {
	moved := false
	for key, entry := range maps.Clone(runs) {
		dir, ok := strings.CutPrefix(key, "folder ")
		if !ok {
			continue
		}
		next, inside := reroot(dir, oldRoot, newRoot)
		if !inside {
			continue
		}
		delete(runs, key)
		moved = true
		nextKey := FolderKey(next)
		if held, ok := runs[nextKey]; ok && held.At.After(entry.At) {
			delete(changed, key)
			continue
		}
		runs[nextKey] = entry
		if changed[key] {
			delete(changed, key)
			changed[nextKey] = true
		}
	}
	return moved
}

// close flushes all pending hook run records and folder root moves to disk on shutdown.
func (b *book) close() error {
	b.mu.Lock()
	var due []*page
	for _, p := range b.pages {
		if p.timer != nil {
			p.timer.Stop()
		}
		if p.dirty() {
			due = append(due, p)
		}
	}
	b.mu.Unlock()
	for _, p := range due {
		b.keep(p)
	}
	return nil
}

// Runs returns the latest run records for the active profile, combining disk with pending folder root moves and unsaved in-memory
// entries.
func (r *Registrant) Runs(cfg *config.Config) map[string]Ran {
	path := runsFile(cfg)
	out := readRuns(path)
	r.book.mu.Lock()
	defer r.book.mu.Unlock()
	if p := r.book.pages[path]; p != nil {
		for _, roots := range p.moved {
			rerootRuns(out, nil, roots[0], roots[1])
		}
		for key := range p.changed {
			out[key] = p.runs[key]
		}
	}
	return out
}
