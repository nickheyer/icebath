package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ends of the files of an ask of another icebath about one of its services, and of the mark of a service a person took down
const (
	askExt  = ".ask"
	markExt = ".down"
)

// Folder of the settings every profile shares that the services of every icebath of this computer are kept in: the marks of those a person
// took down and the asks of one icebath of another, both made and removed in the folder itself so one look at it tells whether any came
// or went, and in the folder live within it the state of the services of each icebath that runs
func (r *Runner) servicesFolder() string {
	return filepath.Join(r.config.Dir(), "services")
}

// File of the mark of a service a person took down
func (r *Runner) markPath(name string) string {
	return filepath.Join(r.servicesFolder(), name+markExt)
}

// File of an ask of the icebath of the id, the end naming it among the others
func (r *Runner) askPath(id, end string) string {
	return filepath.Join(r.servicesFolder(), id+"."+end+askExt)
}

// File of the state of the services of an icebath while it runs, by its end: the state, the lock it holds while it runs
func (r *Runner) pagePath(id, ext string) string {
	return filepath.Join(r.servicesFolder(), "live", id+ext)
}

// What the mark of a service taken down holds
type mark struct {
	At time.Time `json:"at"`
}

// Whether a person took the service down, which every icebath of this computer keeps
func (r *Runner) marked(name string) bool {
	return fsx.IsFile(r.markPath(name))
}

// Keeps the service down in every icebath of this computer until a person brings it up
func (r *Runner) mark(name string) error {
	data, err := json.Marshal(mark{At: time.Now()})
	if err != nil {
		return err
	}
	return fsx.Write(r.markPath(name), data, 0o600)
}

// Lets the service come up in every icebath of this computer
func (r *Runner) unmark(name string) error {
	if err := os.Remove(r.markPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// The services of one icebath as it keeps them in the settings folder while it runs
type page struct {
	PID      int        `json:"pid"`
	Server   bool       `json:"server,omitempty"`
	Since    time.Time  `json:"since"`
	Services []Standing `json:"services"`
}

// The services of the page, each said to be of its icebath
func (p page) standings() []Standing {
	out := make([]Standing, 0, len(p.Services))
	for _, standing := range p.Services {
		standing.PID, standing.Server, standing.Elsewhere = p.PID, p.Server, true
		out = append(out, standing)
	}
	return out
}

// Keeps the state of this icebath's services in the settings folder for the other icebaths of this computer, when it changed since it
// was last kept
func (r *Runner) publish() {
	s := &r.services
	s.mu.Lock()
	// The lock of this icebath's place that could not be taken before is tried again, so its services are kept once it can be
	if s.held == nil && !s.halting {
		r.present()
	}
	due := s.dirty && s.held != nil && !s.halting
	if due {
		s.dirty = false
	}
	id, since := s.id, s.since
	s.mu.Unlock()
	if !due {
		return
	}
	r.mu.Lock()
	serving := r.serving
	r.mu.Unlock()
	data, err := json.Marshal(page{PID: os.Getpid(), Server: serving, Since: since, Services: r.here()})
	if err == nil {
		err = fsx.Write(r.pagePath(id, recordExt), data, 0o600)
	}
	if err != nil {
		// Kept again at the next look
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		log.Debug().Err(err).Msg("The state of the services could not be kept for the other icebaths of this computer")
	}
}

// Lets go of the state of this icebath's services as it stops, and of the asks of it nobody took up
func (r *Runner) unpublish() {
	s := &r.services
	s.mu.Lock()
	held, id := s.held, s.id
	s.held = nil
	s.mu.Unlock()
	if held == nil {
		return
	}
	r.forsake(id)
	held()
}

// Removes the files of an icebath's services: its page, its asks and its lock, while the caller holds the lock
func (r *Runner) forsake(id string) {
	os.Remove(r.pagePath(id, recordExt))
	asks, _ := filepath.Glob(r.askPath(id, "*"))
	for _, ask := range asks {
		os.Remove(ask)
	}
	os.Remove(r.pagePath(id, lockExt))
}

// The page of an icebath of this computer, false for one that does not read
func readPage(path string) (page, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return page{}, false
	}
	var read page
	if json.Unmarshal(data, &read) != nil || read.PID <= 0 {
		return page{}, false
	}
	return read, true
}

// Pages of the other icebaths of this computer that keep services in the settings folder, by their ids, oldest first. A page whose icebath
// ended without letting go of it is removed
func (r *Runner) pages() map[string]page {
	s := &r.services
	s.mu.Lock()
	own := s.id
	s.mu.Unlock()
	matches, _ := filepath.Glob(r.pagePath("*", recordExt))
	out := map[string]page{}
	for _, path := range matches {
		id := strings.TrimSuffix(filepath.Base(path), recordExt)
		if id == own {
			continue
		}
		release, free, err := fsx.TryLock(r.pagePath(id, lockExt))
		if err != nil {
			continue
		}
		if free {
			r.forsake(id)
			release()
			continue
		}
		if read, ok := readPage(path); ok {
			out[id] = read
		}
	}
	return out
}

// The services of every other icebath of this computer that keeps them in the settings folder, the icebath that began first first
func (r *Runner) others() []Standing {
	pages := r.pages()
	ids := make([]string, 0, len(pages))
	for id := range pages {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		if c := pages[a].Since.Compare(pages[b].Since); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	var out []Standing
	for _, id := range ids {
		out = append(out, pages[id].standings()...)
	}
	return out
}

// The page of the icebath of the process and its id, false when no icebath of that process keeps services here
func (r *Runner) pageOf(pid int) (page, string, bool) {
	for id, found := range r.pages() {
		if found.PID == pid {
			return found, id, true
		}
	}
	return page{}, "", false
}

// What an icebath asks another about one of its services
type wish struct {
	Name string    `json:"name"`
	Verb string    `json:"verb"`
	At   time.Time `json:"at"`
}

// Asks the icebath of the process to do the verb to its service, which it does within a few seconds
func (r *Runner) askOf(pid int, name, verb string) (string, error) {
	found, id, ok := r.pageOf(pid)
	if !ok {
		return "", fmt.Errorf("No icebath of process %d keeps services on this computer now.", pid)
	}
	standings := found.standings()
	i := slices.IndexFunc(standings, func(s Standing) bool { return s.Name == strings.ToLower(strings.TrimSpace(name)) })
	if i < 0 {
		return "", unknownService(name, standings)
	}
	if verb == VerbRestart && !standings[i].Wanted {
		return "", fmt.Errorf("%s is down there, so there is nothing to start again. Bring it up instead.", standings[i].Title)
	}
	data, err := json.Marshal(wish{Name: standings[i].Name, Verb: verb, At: time.Now()})
	if err != nil {
		return "", err
	}
	if verb == VerbUp {
		// Every icebath of this computer brings it up with the mark gone, and the one asked also when it stayed down for good
		if err := r.unmark(standings[i].Name); err != nil {
			return "", fmt.Errorf("%s could not be brought up for every icebath of this computer: %v.", standings[i].Title, err)
		}
	}
	if err := fsx.Write(r.askPath(id, strs.Random(8)), data, 0o600); err != nil {
		return "", fmt.Errorf("The icebath of process %d could not be asked: %v.", pid, err)
	}
	switch verb {
	case VerbOnce:
		return fmt.Sprintf("Asked the icebath of process %d to run %s once, which it does within a few seconds.", pid, standings[i].Title), nil
	case VerbUp:
		return fmt.Sprintf("Asked the icebath of process %d to bring %s up, which it does within a few seconds.", pid, standings[i].Title), nil
	}
	return fmt.Sprintf("Asked the icebath of process %d to start %s again, which it does within a few seconds.", pid, standings[i].Title), nil
}

// Does what other icebaths asked of this one's services since the last look, each ask taken once
func (r *Runner) answer() {
	s := &r.services
	s.mu.Lock()
	id, halting := s.id, s.halting
	s.mu.Unlock()
	if halting {
		return
	}
	asks, _ := filepath.Glob(r.askPath(id, "*"))
	for _, path := range asks {
		data, err := os.ReadFile(path)
		os.Remove(path)
		var asked wish
		if err != nil || json.Unmarshal(data, &asked) != nil {
			continue
		}
		done, err := r.Control(asked.Name, asked.Verb, 0)
		if err != nil {
			log.Warn().Str("service", asked.Name).Str("verb", asked.Verb).Err(err).Msg("Another icebath asked something of a service that could not be done")
			continue
		}
		log.Info().Str("service", asked.Name).Str("verb", asked.Verb).Str("done", done).Msg("Another icebath asked something of a service")
	}
}
