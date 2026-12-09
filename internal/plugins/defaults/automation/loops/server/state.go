package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// States of a loop and of a heartbeat
const (
	active = "active"
	paused = "paused"
	done   = "done"
)

// Modes of a loop: on a fixed interval, or at a pace it sets itself, waiting longer while nothing changes
const (
	modeInterval = "interval"
	modePaced    = "paced"
)

// Kinds of what wakes a session up, which are the sources of their runs
const (
	KindLoop      = "loop"
	KindHeartbeat = "heartbeat"
)

// A prompt that wakes a session up again and again, set with /loop
type Loop struct {
	Prompt string `json:"prompt"`
	Status string `json:"status"`
	Mode   string `json:"mode"`
	// Time between wakeups asked for, and the wait before the next one
	Interval time.Duration `json:"interval,omitempty"`
	Delay    time.Duration `json:"delay,omitempty"`
	// Wakeups it makes and ends, none for no end, and the most before it pauses when it has no end
	Times    int `json:"times,omitempty"`
	MaxTicks int `json:"max_ticks,omitempty"`
	// What ends it once the judge finds it met
	Until   string    `json:"until,omitempty"`
	Fired   int       `json:"fired"`
	Created time.Time `json:"created_at"`
	Last    time.Time `json:"last_fired_at,omitzero"`
	Next    time.Time `json:"next_at"`
	// A wakeup is running and its reply is not judged yet
	Awaiting bool `json:"awaiting,omitempty"`
	// Digest of the last report, which a loop at its own pace compares the next one with
	Digest string `json:"digest,omitempty"`
	// Why it paused or ended
	Reason string `json:"reason,omitempty"`
	// Writable lists the folders its wakeups change without asking, besides the session's folder.
	Writable []string `json:"writable,omitempty"`
}

// A prompt that comes back to a session whenever it sits idle for its interval, set with /heartbeat
type Heartbeat struct {
	Prompt   string        `json:"prompt"`
	Interval time.Duration `json:"interval"`
	Status   string        `json:"status"`
	Created  time.Time     `json:"created_at"`
	Last     time.Time     `json:"last_fired_at,omitzero"`
	Count    int           `json:"count,omitempty"`
	// A wakeup is running
	Awaiting bool `json:"awaiting,omitempty"`
	// Writable lists the folders its wakeups change without asking, besides the session's folder.
	Writable []string `json:"writable,omitempty"`
}

// What a session has set
type Set struct {
	Loop      *Loop      `json:"loop,omitempty"`
	Heartbeat *Heartbeat `json:"heartbeat,omitempty"`
}

// Loops and heartbeats of one profile, by session, kept in loops/loops.json of its folder, each change made under a lock of the file
type Store struct {
	dir string
	// What was read of the files of loops, shared by every store of this icebath
	files *shelf
	// woken is the Loops channel that each write signals.
	woken chan struct{}
}

// How long a change waits for another icebath to let go of the lock of the loops
const lockWait = 10 * time.Second

// Store of the loops of the profile of the settings
func (l *Loops) storeOf(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "loops"), files: &l.files, woken: l.woken}
}

func (s *Store) path() string { return filepath.Join(s.dir, "loops.json") }

// What the sessions set as the file holds it, each set, loop and heartbeat the caller's own. The file read again only once it changed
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

// What the sessions set as the bytes of the file hold it
func (s *Store) decode(data []byte) (map[string]*Set, error) {
	sets := map[string]*Set{}
	if err := json.Unmarshal(data, &sets); err != nil {
		return nil, fmt.Errorf("The loops file %s can't be read: %v. Fix or move it to set loops again.", s.path(), err)
	}
	return sets, nil
}

// Changes what the sessions set under the lock of the file, read from the file itself. Sessions left with nothing are dropped, and the file
// is written only when what it would hold differs from what it holds
func (s *Store) Change(ctx context.Context, change func(sets map[string]*Set) error) error {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".loops.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	path := s.path()
	held, err := os.ReadFile(path)
	existed := err == nil
	sets := map[string]*Set{}
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if sets, err = s.decode(held); err != nil {
			return err
		}
	}
	if err := change(sets); err != nil {
		return err
	}
	for session, set := range sets {
		if set == nil || (set.Loop == nil && set.Heartbeat == nil) {
			delete(sets, session)
		}
	}
	// A file is made only once a profile has a loop
	if !existed && len(sets) == 0 {
		return nil
	}
	data, err := json.MarshalIndent(sets, "", "  ")
	if err != nil {
		return err
	}
	if data = append(data, '\n'); existed && bytes.Equal(data, held) {
		return nil
	}
	defer s.files.forget(path)
	if err := fsx.Replace(path, data, 0o600); err != nil {
		return err
	}
	select {
	case s.woken <- struct{}{}:
	default:
	}
	return nil
}

// Most files of loops kept as read at once, past which they are all let go
const keptFiles = 64

// A loops.json as read: its version just before it was read (fsx.Settled), kept only from a settled file, and what it held
type loaded struct {
	version string
	sets    map[string]*Set
}

// The files of loops as read, by path, each kept while it stays as it was
type shelf struct {
	mu   sync.Mutex
	kept map[string]loaded
}

// What the file at the path held as last read, a copy of its own, while it keeps the version it was read at and is settled, as one changed
// a moment ago may change again without its version moving
func (f *shelf) held(path, version string, settled bool) (map[string]*Set, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept, ok := f.kept[path]
	if !ok || !settled || version == "" || kept.version != version {
		return nil, false
	}
	return copied(kept.sets), true
}

// Keeps what the file at the path held as read
func (f *shelf) keep(path string, read loaded) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil || len(f.kept) >= keptFiles {
		f.kept = map[string]loaded{}
	}
	f.kept[path] = read
}

// Lets go of what was read of the file at the path, as it is written or found gone
func (f *shelf) forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}

// Copy of the sets with a set, a loop and a heartbeat of its own for each session, nil where one is nil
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

// What the session set, a new set when it has none
func of(sets map[string]*Set, session string) *Set {
	if sets[session] == nil {
		sets[session] = &Set{}
	}
	return sets[session]
}

// waiting reports whether a wakeup of the set runs, which its loop or its heartbeat waits to hear the end of
func (s *Set) waiting() bool {
	return (s.Loop != nil && s.Loop.Awaiting) || (s.Heartbeat != nil && s.Heartbeat.Awaiting)
}

// follow moves the loop and the heartbeat of a session onto the session a compression continued it in, each unless the continuation has
// one of its own, which then stays where it was set. A set left with nothing is dropped when the change is written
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

// superseded ends what a session a compression continued still has after follow: a loop or a heartbeat the continuation has one of its
// own in place of, set there since. No turn runs in the session again, so neither ever wakes it, and neither is told as going on
func superseded(set *Set) {
	if set == nil {
		return
	}
	if loop := set.Loop; loop != nil && loop.Status != done {
		loop.Status, loop.Reason = done, "Its session went on in a new session after a summary, which has a loop of its own."
	}
	if beat := set.Heartbeat; beat != nil && beat.Status != done {
		beat.Status = done
	}
}

// adopt hands the loops and the heartbeats of the sessions a compression continued into the session on to it, the nearest of them first,
// as the scan of the loops does, so a command in the continuation finds what the conversation set before the summary. An earlier session
// whose wakeup runs keeps its own until the wakeup ended, and the scan hands it on then
func adopt(sets map[string]*Set, session string, earlier []string) {
	for _, from := range earlier {
		if set := sets[from]; set != nil && !set.waiting() {
			follow(sets, from, session)
			superseded(set)
		}
	}
}
