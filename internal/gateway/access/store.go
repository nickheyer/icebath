package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// folder stores per-profile chat app access control data inside the profile directory.
// File tools cannot write here, and unauthenticated exports exclude it.
const folder = "pairing"

// File names inside the pairing access folder: approved/blocked users, pending pairing state, joined threads, and lock file.
const (
	peopleFile  = "people.json"
	waitingFile = "pairing.json"
	threadsFile = "threads.json"
	lockFile    = ".lock"
)

// lockWait is the maximum time to wait for another icebath process holding the folder lock.
const lockWait = 10 * time.Second

// welcomeLife is how long an approval confirmation stays queued when no live process could deliver it immediately.
const welcomeLife = time.Hour

// Thread tracking retention limits: oldest threads are evicted beyond threadsKept or after threadsLife.
const (
	threadsKept = 4096
	threadsLife = 90 * 24 * time.Hour
)

// Person represents an approved or blocked user on a chat app.
type Person struct {
	// Platform is the normalized chat app name.
	Platform string `json:"-"`
	// User is the sender ID reported by the chat app.
	User string `json:"user"`
	// Name is the display name and Aliases are alternate IDs recorded when added.
	Name    string    `json:"name,omitempty"`
	Aliases []string  `json:"aliases,omitempty"`
	At      time.Time `json:"at"`
}

// Asking represents a pending pairing request. Only a salted hash of the code is stored, never the code itself.
type Asking struct {
	// ID is the approval identifier used when listing or resolving the request, and Platform is its chat app.
	ID       string `json:"-"`
	Platform string `json:"-"`
	Hash     string `json:"hash"`
	Salt     string `json:"salt"`
	User     string `json:"user"`
	Name     string `json:"name,omitempty"`
	// Aliases stores alternate sender IDs carried over to the approved Person entry.
	Aliases []string `json:"aliases,omitempty"`
	// Chat is the chat ID where the pairing code was issued.
	Chat string    `json:"chat,omitempty"`
	At   time.Time `json:"at"`
}

// people holds approved and blocked user lists keyed by chat app name.
type people struct {
	Approved map[string][]Person `json:"approved,omitempty"`
	Blocked  map[string][]Person `json:"blocked,omitempty"`
}

// waiting holds pending pairing requests, notification and denial cooldown timestamps,
// failed code attempt counters and lockout deadline, and queued approval notices.
type waiting struct {
	Requests map[string]map[string]*Asking `json:"requests,omitempty"`
	Asked    map[string]time.Time          `json:"asked,omitempty"`
	Declined map[string]time.Time          `json:"declined,omitempty"`
	Failures int                           `json:"failures,omitempty"`
	Locked   time.Time                     `json:"locked,omitzero"`
	Welcomes []welcome                     `json:"welcomes,omitempty"`
}

// welcome records an approval notice pending delivery in the chat where the pairing code was issued.
type welcome struct {
	Platform string    `json:"app"`
	Chat     string    `json:"chat"`
	At       time.Time `json:"at"`
}

// thread records a thread where the bot has participated so subsequent messages do not require a mention.
type thread struct {
	Platform string    `json:"app"`
	Chat     string    `json:"chat"`
	Thread   string    `json:"thread"`
	At       time.Time `json:"at"`
}

// read caches the last parsed file contents alongside its fsx.Settled version token.
type read struct {
	version string
	held    any
}

// store manages per-profile access JSON files under a file lock so multiple icebath processes can share state safely.
// Atomic whole-file writes allow lockless reads that re-parse only when the file version changes.
type store struct {
	dir   string
	mu    sync.Mutex
	reads map[string]read
	// owner raises pairing changes for profile, the profile whose files these are, when a change moves what clients show.
	owner   *Access
	profile string
}

// Folder returns the directory holding chat app access files for the active profile.
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), folder)
}

// load returns the current decoded contents of name, re-reading only when its version changes
// or immediately after recent writes where the mtime token may not yet have stabilized.
// Missing files return a zero value without error; malformed JSON returns an error naming the file.
func load[T any](s *store, name string) (T, error) {
	var zero T
	path := filepath.Join(s.dir, name)
	version, settled := fsx.Settled(path)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return zero, nil
	} else if err != nil {
		return zero, err
	}
	s.mu.Lock()
	last, ok := s.reads[name]
	s.mu.Unlock()
	if ok && settled && last.version == version {
		return last.held.(T), nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	var held T
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &held); err != nil {
			return zero, fmt.Errorf("cannot read %s: %v; fix or move the file and retry", filepath.Clean(path), err)
		}
	}
	s.mu.Lock()
	if settled {
		s.reads[name] = read{version: version, held: held}
	} else {
		delete(s.reads, name)
	}
	s.mu.Unlock()
	return held, nil
}

// save writes name only when the serialized JSON changed, deleting the file when empty.
func save[T any](s *store, name string, before []byte, held T) error {
	after, err := json.MarshalIndent(held, "", "  ")
	if err != nil {
		return err
	}
	if bytes.Equal(before, after) {
		return nil
	}
	path := filepath.Join(s.dir, name)
	s.mu.Lock()
	delete(s.reads, name)
	s.mu.Unlock()
	if string(after) == "{}" || string(after) == "null" || string(after) == "[]" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return fsx.Write(path, append(after, '\n'), 0o600)
}

// written returns canonical indented JSON for dirty checking.
func written(held any) []byte {
	data, _ := json.MarshalIndent(held, "", "  ")
	return data
}

// lock acquires the directory lock file, creating the store directory with 0700 permissions if missing.
func (s *store) lock(ctx context.Context) (release func(), err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	return fsx.Lock(ctx, filepath.Join(s.dir, lockFile), lockWait)
}

// people returns the cached approved and blocked user lists. Callers must not mutate the returned slices.
func (s *store) people() (people, error) {
	return load[people](s, peopleFile)
}

// change runs fn with cloned mutable copies of people and waiting under the folder lock, saving modified files on success.
func (s *store) change(ctx context.Context, change func(p *people, w *waiting) error) error {
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	shared, err := s.people()
	if err != nil {
		return err
	}
	held, err := load[waiting](s, waitingFile)
	if err != nil {
		return err
	}
	p, w := shared.clone(), held.clone()
	had, waited, asked := written(p), written(w), written(held.Requests)
	if err := change(&p, &w); err != nil {
		return err
	}
	if err := save(s, peopleFile, had, p.trimmed()); err != nil {
		return err
	}
	if err := save(s, waitingFile, waited, w.trimmed()); err != nil {
		return err
	}
	// Approved and blocked people and pending codes are what clients show; rate limit counters are not.
	if s.owner != nil && (!bytes.Equal(had, written(p)) || !bytes.Equal(asked, written(w.Requests))) {
		s.owner.paired(s.profile)
	}
	return nil
}

// clone returns a deep copy of the people maps and slices.
func (p people) clone() people {
	out := people{Approved: map[string][]Person{}, Blocked: map[string][]Person{}}
	for app, list := range p.Approved {
		out.Approved[app] = slices.Clone(list)
	}
	for app, list := range p.Blocked {
		out.Blocked[app] = slices.Clone(list)
	}
	return out
}

// trimmed deletes empty per-app slices before writing to disk.
func (p people) trimmed() people {
	for _, lists := range []map[string][]Person{p.Approved, p.Blocked} {
		for app, list := range lists {
			if len(list) == 0 {
				delete(lists, app)
			}
		}
	}
	return p
}

// clone returns a deep copy of waiting state.
func (w waiting) clone() waiting {
	out := waiting{Requests: map[string]map[string]*Asking{}, Asked: map[string]time.Time{}, Declined: map[string]time.Time{},
		Failures: w.Failures, Locked: w.Locked, Welcomes: slices.Clone(w.Welcomes)}
	for app, requests := range w.Requests {
		out.Requests[app] = map[string]*Asking{}
		for id, asking := range requests {
			if asking != nil {
				copied := *asking
				out.Requests[app][id] = &copied
			}
		}
	}
	for key, at := range w.Asked {
		out.Asked[key] = at
	}
	for key, at := range w.Declined {
		out.Declined[key] = at
	}
	return out
}

// trimmed deletes empty per-app request maps before writing to disk.
func (w waiting) trimmed() waiting {
	for app, requests := range w.Requests {
		if len(requests) == 0 {
			delete(w.Requests, app)
		}
	}
	return w
}

// prune removes expired pairing requests, cooldown timestamps, lockouts, and stale welcome notices.
func (w *waiting) prune(now time.Time, lifetime, interval, declined time.Duration) {
	for _, requests := range w.Requests {
		for id, asking := range requests {
			if now.Sub(asking.At) > lifetime {
				delete(requests, id)
			}
		}
	}
	for key, at := range w.Asked {
		if now.Sub(at) > interval {
			delete(w.Asked, key)
		}
	}
	for key, at := range w.Declined {
		if now.Sub(at) > declined {
			delete(w.Declined, key)
		}
	}
	if !w.Locked.IsZero() && !now.Before(w.Locked) {
		w.Locked = time.Time{}
	}
	w.Welcomes = slices.DeleteFunc(w.Welcomes, func(told welcome) bool { return now.Sub(told.At) > welcomeLife })
}

// joined returns when the bot was last recorded in the given thread, or false if not recorded.
func (s *store) joined(app, chat, id string) (time.Time, bool) {
	threads, err := load[[]thread](s, threadsFile)
	if err != nil {
		return time.Time{}, false
	}
	at := slices.IndexFunc(threads, func(t thread) bool { return t.Platform == app && t.Chat == chat && t.Thread == id })
	if at < 0 {
		return time.Time{}, false
	}
	return threads[at].At, true
}

// join records bot participation in the thread, updating the store at most once per day for active threads and evicting old entries.
func (s *store) join(ctx context.Context, app, chat, id string, now time.Time) error {
	if at, ok := s.joined(app, chat, id); ok && now.Sub(at) < 24*time.Hour {
		return nil
	}
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	shared, err := load[[]thread](s, threadsFile)
	if err != nil {
		return err
	}
	had := written(shared)
	threads := slices.DeleteFunc(slices.Clone(shared), func(t thread) bool {
		return now.Sub(t.At) > threadsLife || t.Platform == app && t.Chat == chat && t.Thread == id
	})
	threads = append(threads, thread{Platform: app, Chat: chat, Thread: id, At: now})
	if over := len(threads) - threadsKept; over > 0 {
		threads = threads[over:]
	}
	return save(s, threadsFile, had, threads)
}
