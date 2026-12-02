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
}

// How long a change waits for another icebath to let go of the lock of the loops
const lockWait = 10 * time.Second

// Store of the loops of the profile of the settings
func (l *Loops) storeOf(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "loops"), files: &l.files}
}

func (s *Store) path() string { return filepath.Join(s.dir, "loops.json") }

// What the sessions set as the file holds it, each set, loop and heartbeat the caller's own; the file read again only once it changed
func (s *Store) Load() (map[string]*Set, error) {
	path := s.path()
	read := time.Now()
	info, err := os.Stat(path)
	if err == nil {
		if sets, ok := s.files.held(path, info); ok {
			return sets, nil
		}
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
	if info != nil {
		s.files.keep(path, loaded{file: info, read: read, sets: copied(sets)})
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

// Changes what the sessions set under the lock of the file, read from the file itself; sessions left with nothing are dropped, and the file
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
	data, err := json.MarshalIndent(sets, "", "  ")
	if err != nil {
		return err
	}
	if data = append(data, '\n'); existed && bytes.Equal(data, held) {
		return nil
	}
	defer s.files.forget(path)
	return fsx.Replace(path, data, 0o600)
}

// How long after a change of a file its size and time of change may still not tell it from a change right after it, as a file system may
// keep the time of change to the second or two
const settle = 2 * time.Second

// Most files of loops kept as read at once, past which they are all let go
const keptFiles = 64

// A loops.json as read: the file then, when it was read, and what it held
type loaded struct {
	file os.FileInfo
	read time.Time
	sets map[string]*Set
}

// The files of loops as read, by path, each kept while it stays as it was
type shelf struct {
	mu   sync.Mutex
	kept map[string]loaded
}

// What the file at the path held as last read, a copy of its own, while the facts are those of the file read and unchanged since: the same
// file of the same size and time of change, read long enough after that change that no later one could keep its time
func (f *shelf) held(path string, info os.FileInfo) (map[string]*Set, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept, ok := f.kept[path]
	if !ok || !os.SameFile(kept.file, info) || info.Size() != kept.file.Size() || !info.ModTime().Equal(kept.file.ModTime()) ||
		kept.read.Sub(kept.file.ModTime()) < settle {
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
