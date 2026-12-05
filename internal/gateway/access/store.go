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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Folder of a profile that keeps who may write to its chat apps. The file tools never write there, and no export, archive or copy made
// without credentials takes it along
const folder = "pairing"

// Files of the folder: the people let in and shut out, the pairing codes that wait with what holds strangers off, and the threads the bot
// takes part in
const (
	peopleFile  = "people.json"
	waitingFile = "pairing.json"
	threadsFile = "threads.json"
	lockFile    = ".lock"
)

// Longest a change waits for another icebath that changes the same profile's files
const lockWait = 10 * time.Second

// How long someone just approved is still told so, when no icebath that holds the profile's connections could tell them sooner
const welcomeLife = time.Hour

// Threads remembered for one profile, the ones written in longest ago let go first, and how long one is remembered
const (
	threadsKept = 4096
	threadsLife = 90 * 24 * time.Hour
)

// Someone the user let in or shut out on one chat app
type Person struct {
	// App they are on, by its name
	Platform string `json:"-"`
	// Id of theirs on the app, as the app told it
	User string `json:"user"`
	// What they are called there, and the other things the app knew them by when they were added
	Name    string    `json:"name,omitempty"`
	Aliases []string  `json:"aliases,omitempty"`
	At      time.Time `json:"at"`
}

// A stranger who was given a pairing code and waits to be approved. The code itself is never kept, only what proves one
type Asking struct {
	// Id the request is approved or denied by where it is listed, and the app it came on
	ID       string `json:"-"`
	Platform string `json:"-"`
	Hash     string `json:"hash"`
	Salt     string `json:"salt"`
	User     string `json:"user"`
	Name     string `json:"name,omitempty"`
	// Other things the app knew the sender by, kept with the user once approved
	Aliases []string `json:"aliases,omitempty"`
	// Chat the code was given in
	Chat string    `json:"chat,omitempty"`
	At   time.Time `json:"at"`
}

// The people of a profile, by app
type people struct {
	Approved map[string][]Person `json:"approved,omitempty"`
	Blocked  map[string][]Person `json:"blocked,omitempty"`
}

// What waits of a profile: the pairing codes given by app and id, when each sender last was given a code or told that none can be had and
// when each was last declined, by app and a form of the sender, the wrong codes typed in a row with the time until which none is taken,
// and the people just approved who are still to be told so in their chats
type waiting struct {
	Requests map[string]map[string]*Asking `json:"requests,omitempty"`
	Asked    map[string]time.Time          `json:"asked,omitempty"`
	Declined map[string]time.Time          `json:"declined,omitempty"`
	Failures int                           `json:"failures,omitempty"`
	Locked   time.Time                     `json:"locked,omitzero"`
	Welcomes []welcome                     `json:"welcomes,omitempty"`
}

// Someone just approved who is still to be told so, in the chat their pairing code was given in
type welcome struct {
	Platform string    `json:"app"`
	Chat     string    `json:"chat"`
	At       time.Time `json:"at"`
}

// A thread the bot takes part in, so what is written there needs the bot named no more
type thread struct {
	Platform string    `json:"app"`
	Chat     string    `json:"chat"`
	Thread   string    `json:"thread"`
	At       time.Time `json:"at"`
}

// One file as it was last read: what it held, and its version then (fsx.Settled), kept only from a settled file
type read struct {
	version string
	held    any
}

// What one profile keeps of who may write to its chat apps, in the folder of the profile. Every change is made under the lock file of the
// folder and lands as a whole file, so any number of icebaths share it. A read takes the files as they stand and reads one again only
// once it changed
type store struct {
	dir   string
	mu    sync.Mutex
	reads map[string]read
}

// Folder of the profile of the settings that keeps who may write to its chat apps
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), folder)
}

// load returns the named file's current contents. It reads the file again only when its version changed, and on every load shortly after
// a change, because a change right after another may keep the version: access must never be read from an outdated file. A missing file
// is empty, and an unreadable one is an error that names it.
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
			return zero, fmt.Errorf("The file %s can't be read: %v. Fix or move it, then try again.", filepath.Clean(path), err)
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

// Writes the file of the name when what it holds differs from what it held, removing a file that would hold nothing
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

// What a value is written as, for telling whether a change changed it
func written(held any) []byte {
	data, _ := json.MarshalIndent(held, "", "  ")
	return data
}

// Takes the lock every change of the folder is made under, waiting a while for another icebath that holds it. The folder is made when
// missing, for the user alone
func (s *store) lock(ctx context.Context) (release func(), err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	return fsx.Lock(ctx, filepath.Join(s.dir, lockFile), lockWait)
}

// The people let in and shut out. The lists are shared with every other read, so they are never changed in place
func (s *store) people() (people, error) {
	return load[people](s, peopleFile)
}

// change applies the change function to the people and pending codes under the folder lock, and saves each file the function modified
// when it returns without an error. The function owns the values it receives and may write to them.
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
	had, waited := written(p), written(w)
	if err := change(&p, &w); err != nil {
		return err
	}
	if err := save(s, peopleFile, had, p.trimmed()); err != nil {
		return err
	}
	return save(s, waitingFile, waited, w.trimmed())
}

// The people in maps and lists of their own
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

// The people without the apps that have none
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

// What waits in maps of its own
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

// What waits without the apps nobody waits on
func (w waiting) trimmed() waiting {
	for app, requests := range w.Requests {
		if len(requests) == 0 {
			delete(w.Requests, app)
		}
	}
	return w
}

// Lets go of the codes that ran out and of the marks too old to hold anyone off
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

// When the bot was last seen to take part in the thread of the chat, false when it does not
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

// Remembers that the bot takes part in the thread of the chat, the threads written in longest ago let go past the number kept. A thread
// remembered within the last day is left as it is, so a busy thread writes the file once a day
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
