package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Lifecycle states for loops and heartbeats.
const (
	active = "active"
	paused = "paused"
	done   = "done"
)

// Loop scheduling modes: fixed interval or self-paced backoff.
const (
	modeInterval = "interval"
	modePaced    = "paced"
)

// Wakeup kinds used as runner job sources.
const (
	KindLoop      = "loop"
	KindHeartbeat = "heartbeat"
)

// Loop represents a recurring prompt configured with /loop.
type Loop struct {
	Prompt string `json:"prompt"`
	Status string `json:"status"`
	Mode   string `json:"mode"`
	// Configured fixed interval and current delay before the next wakeup.
	Interval time.Duration `json:"interval,omitempty"`
	Delay    time.Duration `json:"delay,omitempty"`
	// Maximum run count (0 for unlimited) and auto-pause limit when Times is 0.
	Times    int `json:"times,omitempty"`
	MaxTicks int `json:"max_ticks,omitempty"`
	// Natural-language condition evaluated by the judge to stop the loop.
	Until   string    `json:"until,omitempty"`
	Fired   int       `json:"fired"`
	Created time.Time `json:"created_at"`
	Last    time.Time `json:"last_fired_at,omitzero"`
	Next    time.Time `json:"next_at"`
	// Resumed is when the loop last resumed, which counts as setting it again when its session has ended.
	Resumed time.Time `json:"resumed_at,omitzero"`
	// True while a wakeup run is in progress and pending evaluation.
	Awaiting bool `json:"awaiting,omitempty"`
	// Claim names the wakeup in flight, and Prior is the last wakeup time before that claim, which a refund restores.
	Claim string    `json:"claim,omitempty"`
	Prior time.Time `json:"prior_fired_at,omitzero"`
	// Started reports that the wakeup in flight passed its admission check and entered its turn, so it counts even when icebath stops
	// before the turn ends. A claim that never started is refunded instead.
	Started bool `json:"started,omitempty"`
	// Hash of the last reply, used by self-paced loops to detect unchanged output.
	Digest string `json:"digest,omitempty"`
	// Reason the loop paused or ended.
	Reason string `json:"reason,omitempty"`
	// Quiet loops deliver only the final reply of each wakeup to a linked chat, as heartbeats do. A loop set with both --later and
	// --forever is the fixed-schedule heartbeat form and is quiet.
	Quiet bool `json:"quiet,omitempty"`
	// Writable lists directories that wakeups may modify without confirmation, besides the session directory.
	Writable []string `json:"writable,omitempty"`
	// By is the chat app sender who set the loop, or zero when the local user or a client set it. Wakeups wait while that sender may
	// no longer write in the session's chat.
	By tools.Author `json:"by,omitzero"`
}

// Heartbeat represents an inactivity-triggered prompt configured with /heartbeat.
type Heartbeat struct {
	Prompt   string        `json:"prompt"`
	Interval time.Duration `json:"interval"`
	Status   string        `json:"status"`
	Created  time.Time     `json:"created_at"`
	Last     time.Time     `json:"last_fired_at,omitzero"`
	Count    int           `json:"count,omitempty"`
	// Resumed is when the heartbeat last resumed. Idle time counts from it, so resuming never fires a tick that was due while paused.
	Resumed time.Time `json:"resumed_at,omitzero"`
	// True while a heartbeat wakeup run is in progress.
	Awaiting bool `json:"awaiting,omitempty"`
	// Claim names the wakeup in flight, and Prior is the last wakeup time before that claim, which a refund restores.
	Claim string    `json:"claim,omitempty"`
	Prior time.Time `json:"prior_fired_at,omitzero"`
	// Started reports that the wakeup in flight passed its admission check and entered its turn, so it counts even when icebath stops
	// before the turn ends. A claim that never started is refunded instead.
	Started bool `json:"started,omitempty"`
	// Reason the heartbeat paused or ended.
	Reason string `json:"reason,omitempty"`
	// Writable lists directories that wakeups may modify without confirmation, besides the session directory.
	Writable []string `json:"writable,omitempty"`
	// By is the chat app sender who set the heartbeat, or zero when the local user or a client set it. Wakeups wait while that sender
	// may no longer write in the session's chat.
	By tools.Author `json:"by,omitzero"`
}

// claimed reports whether the loop's wakeup in flight is the one named claim. An empty claim matches any wakeup in flight.
func (l *Loop) claimed(claim string) bool {
	return l != nil && l.Awaiting && (claim == "" || l.Claim == claim)
}

// claimed reports whether the heartbeat's wakeup in flight is the one named claim. An empty claim matches any wakeup in flight.
func (h *Heartbeat) claimed(claim string) bool {
	return h != nil && h.Awaiting && (claim == "" || h.Claim == claim)
}

// settle ends the loop's wakeup in flight.
func (l *Loop) settle() {
	l.Awaiting, l.Claim, l.Prior, l.Started = false, "", time.Time{}, false
}

// settle ends the heartbeat's wakeup in flight.
func (h *Heartbeat) settle() {
	h.Awaiting, h.Claim, h.Prior, h.Started = false, "", time.Time{}, false
}

// unclaim ends the loop's wakeup in flight as if it had never been claimed: the run count and the last wakeup time go back to what
// they were, so the tick stays due.
func (l *Loop) unclaim() {
	l.Fired, l.Last = max(l.Fired-1, 0), l.Prior
	l.settle()
}

// unclaim ends the heartbeat's wakeup in flight as if it had never been claimed: the count and the last wakeup time go back to what
// they were, so the tick stays due.
func (h *Heartbeat) unclaim() {
	h.Count, h.Last = max(h.Count-1, 0), h.Prior
	h.settle()
}

// flight describes the wakeup in flight on one loop or heartbeat of a set.
type flight struct {
	// claimed reports that the entry of the wakeup's kind holds the wakeup's claim.
	claimed bool
	status  string
	// since is when the entry was set or last resumed.
	since time.Time
	// started points at the entry's Started flag, or is nil when claimed is false.
	started *bool
	// by is the chat app sender who set the entry.
	by tools.Author
}

// flightOf returns the wakeup in flight on the entry of kind in set, matched against claim.
func flightOf(set *Set, kind, claim string) flight {
	switch {
	case set == nil:
	case kind == KindLoop && set.Loop.claimed(claim):
		return flight{claimed: true, status: set.Loop.Status, since: latest(set.Loop.Created, set.Loop.Resumed), started: &set.Loop.Started,
			by: set.Loop.By}
	case kind == KindHeartbeat && set.Heartbeat.claimed(claim):
		return flight{claimed: true, status: set.Heartbeat.Status, since: latest(set.Heartbeat.Created, set.Heartbeat.Resumed),
			started: &set.Heartbeat.Started, by: set.Heartbeat.By}
	}
	return flight{}
}

// unclaim refunds the wakeup in flight on the entry of kind in set when it holds claim, and reports whether it did.
func unclaim(set *Set, kind, claim string) bool {
	switch {
	case set == nil:
	case kind == KindLoop && set.Loop.claimed(claim):
		set.Loop.unclaim()
		return true
	case kind == KindHeartbeat && set.Heartbeat.claimed(claim):
		set.Heartbeat.unclaim()
		return true
	}
	return false
}

// Set stores the loop and heartbeat configuration for a single session.
type Set struct {
	Loop      *Loop      `json:"loop,omitempty"`
	Heartbeat *Heartbeat `json:"heartbeat,omitempty"`
}

// Store persists loop and heartbeat state for one profile in loops/loops.json under a file lock.
type Store struct {
	dir string
	// Shared file cache across all Store instances in this process.
	files *shelf
	// Signaled whenever a write updates loops.json.
	woken chan struct{}
	// changed is told about each session whose loop or heartbeat a write changed, or nil.
	changed func(session string)
}

// lockWait is the maximum time Change waits to acquire the file lock.
const lockWait = 10 * time.Second

// storeOf returns a Store for the active profile in cfg.
func (l *Loops) storeOf(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "loops"), files: &l.files, woken: l.woken, changed: l.automated}
}

func (s *Store) path() string { return filepath.Join(s.dir, "loops.json") }

// Load returns a deep copy of the profile's stored sets, reusing the cache when loops.json is unchanged.
func (s *Store) Load() (map[string]*Set, error) {
	path := s.path()
	version, settled := fsx.Settled(path)
	if sets, ok := s.files.held(path, version, settled); ok {
		return sets, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.files.forget(path)
		return map[string]*Set{}, nil
	}
	if err != nil {
		return nil, err
	}
	sets, err := s.decode(data)
	if err != nil {
		return nil, err
	}
	if settled && version != "" {
		s.files.keep(path, loaded{version: version, sets: copied(sets)})
	} else {
		s.files.forget(path)
	}
	return sets, nil
}

// decode unmarshals loops.json bytes into session sets. A person may edit the file, so a null document reads as no sets and a session
// set to null is left out, as a write prunes it, and no reader meets a nil map or a nil set.
func (s *Store) decode(data []byte) (map[string]*Set, error) {
	sets := map[string]*Set{}
	if err := json.Unmarshal(data, &sets); err != nil {
		return nil, fmt.Errorf("Cannot read loops file %s: %v. Fix or remove it to configure loops again.", s.path(), err)
	}
	if sets == nil {
		return map[string]*Set{}, nil
	}
	maps.DeleteFunc(sets, func(_ string, set *Set) bool { return set == nil })
	return sets, nil
}

// Change applies a locked read-modify-write update to loops.json, pruning empty sets
// and skipping writes when the serialized content is unchanged. Once the lock is released, each session whose entries the write
// changed is reported, so clients showing that session's controls stay current.
func (s *Store) Change(ctx context.Context, change func(sets map[string]*Set) error) error {
	changed, err := s.write(ctx, change)
	if s.changed != nil {
		for _, session := range changed {
			s.changed(session)
		}
	}
	return err
}

// write performs Change under the file lock and returns the sessions whose entries it changed.
func (s *Store) write(ctx context.Context, change func(sets map[string]*Set) error) ([]string, error) {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".loops.lock"), lockWait)
	if err != nil {
		return nil, err
	}
	defer release()
	path := s.path()
	held, err := os.ReadFile(path)
	existed := err == nil
	sets := map[string]*Set{}
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if sets, err = s.decode(held); err != nil {
			return nil, err
		}
	}
	before := copied(sets)
	if err := change(sets); err != nil {
		return nil, err
	}
	for session, set := range sets {
		if set == nil || (set.Loop == nil && set.Heartbeat == nil) {
			delete(sets, session)
		}
	}
	// Only create loops.json once a profile has entries.
	if !existed && len(sets) == 0 {
		return nil, nil
	}
	data, err := json.MarshalIndent(sets, "", "  ")
	if err != nil {
		return nil, err
	}
	if data = append(data, '\n'); existed && bytes.Equal(data, held) {
		return nil, nil
	}
	defer s.files.forget(path)
	if err := fsx.Replace(path, data, 0o600); err != nil {
		return nil, err
	}
	select {
	case s.woken <- struct{}{}:
	default:
	}
	return differing(before, sets), nil
}

// differing returns the sessions whose entries differ between before and after, in sorted order.
func differing(before, after map[string]*Set) []string {
	seen := make(map[string]bool, len(after))
	var out []string
	look := func(session string) {
		if seen[session] {
			return
		}
		seen[session] = true
		was, _ := json.Marshal(before[session])
		now, _ := json.Marshal(after[session])
		if !bytes.Equal(was, now) {
			out = append(out, session)
		}
	}
	for session := range before {
		look(session)
	}
	for session := range after {
		look(session)
	}
	slices.Sort(out)
	return out
}

// keptFiles is the maximum number of cached loops.json entries before resetting the cache.
const keptFiles = 64

// loaded caches parsed sets alongside the file version recorded by fsx.Settled.
type loaded struct {
	version string
	sets    map[string]*Set
}

// shelf caches parsed loops.json contents keyed by file path.
type shelf struct {
	mu   sync.Mutex
	kept map[string]loaded
}

// held returns a deep copy of cached sets if the file is settled and matches version.
func (f *shelf) held(path, version string, settled bool) (map[string]*Set, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept, ok := f.kept[path]
	if !ok || !settled || version == "" || kept.version != version {
		return nil, false
	}
	return copied(kept.sets), true
}

// keep caches parsed sets for path, resetting the cache when it reaches keptFiles.
func (f *shelf) keep(path string, read loaded) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil || len(f.kept) >= keptFiles {
		f.kept = map[string]loaded{}
	}
	f.kept[path] = read
}

// forget invalidates the cached entry for path.
func (f *shelf) forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}

// copied returns a deep copy of sets.
func copied(sets map[string]*Set) map[string]*Set {
	if sets == nil {
		return nil
	}
	out := make(map[string]*Set, len(sets))
	for session, set := range sets {
		if set == nil {
			out[session] = nil
			continue
		}
		own := &Set{}
		if set.Loop != nil {
			loop := *set.Loop
			own.Loop = &loop
		}
		if set.Heartbeat != nil {
			beat := *set.Heartbeat
			own.Heartbeat = &beat
		}
		out[session] = own
	}
	return out
}

// of returns the Set for session, creating one if absent.
func of(sets map[string]*Set, session string) *Set {
	if sets[session] == nil {
		sets[session] = &Set{}
	}
	return sets[session]
}

// waiting reports whether a loop or heartbeat wakeup is currently running.
func (s *Set) waiting() bool {
	return (s.Loop != nil && s.Loop.Awaiting) || (s.Heartbeat != nil && s.Heartbeat.Awaiting)
}

// follow moves a session's loop and heartbeat to the continuation session unless the continuation already defines its own.
// Empty sets are pruned when Change writes the file.
func follow(sets map[string]*Set, from, to string) {
	set, next := sets[from], of(sets, to)
	if set == nil {
		return
	}
	if set.Loop != nil && next.Loop == nil {
		next.Loop, set.Loop = set.Loop, nil
	}
	if set.Heartbeat != nil && next.Heartbeat == nil {
		next.Heartbeat, set.Heartbeat = set.Heartbeat, nil
	}
}

// superseded marks any loop or heartbeat remaining on a continued session as done because no further turns will run there.
func superseded(set *Set) {
	if set == nil {
		return
	}
	if loop := set.Loop; loop != nil && loop.Status != done {
		loop.Status, loop.Reason = done, "Session continued in a new session after compression, which already has its own loop."
	}
	if beat := set.Heartbeat; beat != nil && beat.Status != done {
		beat.Status, beat.Reason = done, "Session continued in a new session after compression, which already has its own heartbeat."
	}
}

// concluded ends a loop or heartbeat set before its session ended at a conversation boundary (a new session, a reset, a switch, an
// idle or daily reset, a suspension), so reopening the archived conversation never revives its old schedule. A loop or heartbeat
// set after the session ended was asked for on the ended session itself and stays.
func concluded(set *Set, ended time.Time) {
	if loop := set.Loop; loop != nil && loop.Status != done && latest(loop.Created, loop.Resumed).Before(ended) {
		loop.Status, loop.Reason = done, "The session ended, so the loop ended with it."
	}
	if beat := set.Heartbeat; beat != nil && beat.Status != done && latest(beat.Created, beat.Resumed).Before(ended) {
		beat.Status, beat.Reason = done, "The session ended, so the heartbeat ended with it."
	}
}

// latest returns the latest of times.
func latest(times ...time.Time) time.Time {
	var out time.Time
	for _, at := range times {
		if at.After(out) {
			out = at
		}
	}
	return out
}

// adopt migrates loops and heartbeats from earlier sessions in the lineage (nearest first),
// skipping any earlier session with an active wakeup running.
func adopt(sets map[string]*Set, session string, earlier []string) {
	for _, from := range earlier {
		if set := sets[from]; set != nil && !set.waiting() {
			follow(sets, from, session)
			superseded(set)
		}
	}
}
