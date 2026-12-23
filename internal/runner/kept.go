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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// File extensions for cross-process service requests and manually stopped service markers.
const (
	askExt  = ".ask"
	markExt = ".down"
)

// servicesFolder returns the shared services coordination directory under the config root.
func (r *Runner) servicesFolder() string {
	return filepath.Join(r.config.Dir(), "services")
}

// markPath returns the marker file path for a manually stopped service.
func (r *Runner) markPath(name string) string {
	return filepath.Join(r.servicesFolder(), name+markExt)
}

// askPath returns the request file path for sending a command to another runner instance.
func (r *Runner) askPath(id, end string) string {
	return filepath.Join(r.servicesFolder(), id+"."+end+askExt)
}

// pagePath returns the live state or lock file path for a runner instance.
func (r *Runner) pagePath(id, ext string) string {
	return filepath.Join(r.servicesFolder(), "live", id+ext)
}

// mark stores the timestamp when a service was manually stopped.
type mark struct {
	At time.Time `json:"at"`
}

// marked reports whether name has a manual stop marker across this machine.
func (r *Runner) marked(name string) bool {
	return fsx.IsFile(r.markPath(name))
}

// mark creates a manual stop marker for name across all local icebath instances.
func (r *Runner) mark(name string) error {
	data, err := json.Marshal(mark{At: time.Now()})
	if err != nil {
		return err
	}
	return fsx.Write(r.markPath(name), data, 0o600)
}

// unmark removes the manual stop marker for name.
func (r *Runner) unmark(name string) error {
	if err := os.Remove(r.markPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// page is the published service state snapshot for a running icebath instance.
type page struct {
	PID      int        `json:"pid"`
	Server   bool       `json:"server,omitempty"`
	Since    time.Time  `json:"since"`
	Services []Standing `json:"services"`
}

// standings converts the page services into Standing values marked as remote.
func (p page) standings() []Standing {
	out := make([]Standing, 0, len(p.Services))
	for _, standing := range p.Services {
		standing.PID, standing.Server, standing.Elsewhere = p.PID, p.Server, true
		out = append(out, standing)
	}
	return out
}

// publish writes this instance's service state snapshot to disk when dirty.
func (r *Runner) publish() {
	s := &r.services
	s.mu.Lock()
	// Retry acquiring the instance lock if an earlier attempt failed.
	if s.held == nil && !s.halting {
		r.present()
	}
	due := s.dirty && s.held != nil && !s.halting
	if due {
		s.dirty = false
	}
	id, since := s.own(), s.since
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
		// Retry publishing on the next watch cycle.
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		log.Debug().Err(err).Msg("Failed to publish service state for other icebath processes")
	}
}

// unpublish removes this instance's published state and releases its lock on shutdown.
func (r *Runner) unpublish() {
	s := &r.services
	s.mu.Lock()
	held, id := s.held, s.known()
	s.held = nil
	s.mu.Unlock()
	if held == nil {
		return
	}
	r.forsake(id)
	held()
}

// forsake deletes the state, request, and lock files for instance id while the caller owns its lock.
func (r *Runner) forsake(id string) {
	os.Remove(r.pagePath(id, recordExt))
	asks, _ := filepath.Glob(r.askPath(id, "*"))
	for _, ask := range asks {
		os.Remove(ask)
	}
	os.Remove(r.pagePath(id, lockExt))
}

// readPage reads and validates a published service state file, returning false on read or parse errors.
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

// pages returns published service pages for other running icebath instances, cleaning up stale files left by exited processes.
func (r *Runner) pages() map[string]page {
	s := &r.services
	s.mu.Lock()
	own := s.known()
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

// others returns services from all other running icebath instances, sorted by instance start time.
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

// pageOf returns the published page and instance ID for pid, or false if not found.
func (r *Runner) pageOf(pid int) (page, string, bool) {
	for id, found := range r.pages() {
		if found.PID == pid {
			return found, id, true
		}
	}
	return page{}, "", false
}

// wish represents a cross-process service control request.
type wish struct {
	Name string    `json:"name"`
	Verb string    `json:"verb"`
	At   time.Time `json:"at"`
}

// askOf sends a service control request (verb) for service name to the icebath instance running as pid.
func (r *Runner) askOf(pid int, name, verb string) (string, error) {
	found, id, ok := r.pageOf(pid)
	if !ok {
		return "", fmt.Errorf("No running icebath process with PID %d has active services on this machine.", pid)
	}
	standings := found.standings()
	i := slices.IndexFunc(standings, func(s Standing) bool { return s.Name == strings.ToLower(strings.TrimSpace(name)) })
	if i < 0 {
		return "", unknownService(name, standings)
	}
	if verb == VerbRestart && !standings[i].Wanted {
		return "", fmt.Errorf("%s is stopped in that process and cannot be restarted. Start it with up instead.", standings[i].Title)
	}
	data, err := json.Marshal(wish{Name: standings[i].Name, Verb: verb, At: time.Now()})
	if err != nil {
		return "", err
	}
	if verb == VerbUp {
		// Remove the shared stop marker so every instance starts the service, including permanently stopped services in the target process.
		if err := r.unmark(standings[i].Name); err != nil {
			return "", fmt.Errorf("Failed to start %s across all icebath processes: %v.", standings[i].Title, err)
		}
	}
	if err := fsx.Write(r.askPath(id, strs.Random(8)), data, 0o600); err != nil {
		return "", fmt.Errorf("Failed to send service request to process %d: %v.", pid, err)
	}
	switch verb {
	case VerbOnce:
		return fmt.Sprintf("Requested process %d to run %s once. It will take effect within a few seconds.", pid, standings[i].Title), nil
	case VerbUp:
		return fmt.Sprintf("Requested process %d to start %s. It will take effect within a few seconds.", pid, standings[i].Title), nil
	}
	return fmt.Sprintf("Requested process %d to restart %s. It will take effect within a few seconds.", pid, standings[i].Title), nil
}

// answer processes pending service control requests sent to this instance by other icebath processes.
func (r *Runner) answer() {
	s := &r.services
	s.mu.Lock()
	id, halting := s.known(), s.halting
	s.mu.Unlock()
	// Another process asks an instance only through the page it published, which carries its id.
	if halting || id == "" {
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
			log.Warn().Str("service", asked.Name).Str("verb", asked.Verb).Err(err).Msg("Service request from another icebath process failed")
			continue
		}
		log.Info().Str("service", asked.Name).Str("verb", asked.Verb).Str("done", done).Msg("Handled service request from another icebath process")
	}
}
