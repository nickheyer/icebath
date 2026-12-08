// Package uninstall removes icebath from the computer it runs on: the program and everything installing and running it created, profile
// data, or both. Each feature reports what it created outside the profile folders through a registrant, and the host stops, removes and
// reports each item.
package uninstall

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	uninstallconfig "github.com/nickheyer/icebath/v2/internal/uninstall/config"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// DefaultProfile is the built-in profile name that cannot be deleted.
const DefaultProfile = "default"

// NormalizeProfile returns the canonical lower-case profile name.
func NormalizeProfile(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("Give the profile a name.")
	}
	if strings.EqualFold(trimmed, DefaultProfile) {
		return DefaultProfile, nil
	}
	return strings.ToLower(trimmed), nil
}

// ProfileStore supplies profile listing, stopping, and deletion for Uninstall.
type ProfileStore interface {
	List() ([]string, error)
	Dir(name string) string
	Stop(name string) error
	DeleteData(name string) error
	Delete(name, window string) (failure string, failed []string, err error)
}

// Part is the part of icebath a leftover belongs to, which decides the uninstalls that remove it. A leftover can belong to both parts.
type Part uint8

const (
	// Program covers the program and everything installing and running it created. It is removed when the program is removed.
	Program Part = 1 << iota
	// Data covers a profile's data, or every profile's data when the leftover has no profile. It is removed with that data.
	Data
)

// Leftover is one item a feature created outside the profile folders. An uninstall stops it, removes it, or reports why it stays.
type Leftover struct {
	// Title is a short noun phrase for what the item is, such as Sandbox container. Where is only its path, name or address.
	Title, Where string
	Part         Part
	// Profile is the item's profile. It is empty when the item belongs to the whole installation.
	Profile string
	// Runs marks an item that runs, such as a process, a container or a cloud sandbox. It is stopped before anything is removed.
	Runs bool
	// Kept is one statement of 5 to 10 words saying why the item stays in every uninstall. It ends with the command that removes the item
	// when one exists. It is empty when the item can be removed.
	Kept string
	// Paths lists the files and folders the host removes after Remove succeeds, never through a link at their root. A path a running
	// program locks is removed after this process exits. Empty folders named for icebath above a path are removed too.
	Paths []string
	// Again marks Paths that a running icebath can create again, such as a shared cache folder. They are removed once more after every
	// icebath has closed.
	Again bool
	// Remove stops or removes the item. It is nil when removing Paths is all the item needs.
	Remove func(ctx context.Context) error
}

// Registrant reports what one feature left on this computer.
type Registrant interface {
	// Leftovers reads what the feature left without changing anything. It returns quickly and limits any command it runs to a few seconds.
	// An item that could not be checked is returned with a Kept reason that explains why.
	Leftovers(ctx context.Context, cfg *config.Config) []Leftover
}

// Teller is a registrant with notes for the user after an uninstall ends, such as how to install icebath again.
type Teller interface {
	Told(scope Scope) []string
}

// Leftovers is a fixed list of items that never changes after registration.
type Leftovers []Leftover

func (l Leftovers) Leftovers(context.Context, *config.Config) []Leftover { return l }

// Registry collects registrants. A plugin registry is nested in the host's registry.
type Registry struct {
	registrants registry.List[Registrant]
	// host is the uninstall that contains this nested registry. It is nil when this is the host's own registry.
	host *Uninstall
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host returns the uninstall that contains this registry, which plugins use to reach this process's uninstall.
func (r *Registry) Host() *Uninstall {
	return r.host
}

// Leftovers reads every registrant at the same time and returns their items in registration order.
func (r *Registry) Leftovers(ctx context.Context, cfg *config.Config) []Leftover {
	registrants := r.all()
	found := make([][]Leftover, len(registrants))
	var reading sync.WaitGroup
	for i, registrant := range registrants {
		reading.Go(func() { found[i] = registrant.Leftovers(ctx, cfg) })
	}
	reading.Wait()
	var out []Leftover
	for _, leftovers := range found {
		out = append(out, leftovers...)
	}
	return out
}

// told collects every teller's notes for an uninstall with the scope, in registration order.
func (r *Registry) told(scope Scope) []string {
	var out []string
	for _, registrant := range r.all() {
		if teller, ok := registrant.(Teller); ok {
			out = append(out, teller.Told(scope)...)
		}
	}
	return out
}

// all returns every registrant, with each nested registry's registrants in its place.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Asker identifies the window that asked for an uninstall: its id, and its process with the start time that proves it when that process
// runs on this computer. The uninstall spares that process, and the cleanup after icebath closes waits for it to exit.
type Asker struct {
	Window string
	Pid    int
	Start  int64
}

type askerKey struct{}

// Asking returns a context that carries the asking window for uninstall work.
func Asking(ctx context.Context, asker Asker) context.Context {
	return context.WithValue(ctx, askerKey{}, asker)
}

// AskerOf returns the window that asked for the context's uninstall. It is empty when no window asked.
func AskerOf(ctx context.Context) Asker {
	asker, _ := ctx.Value(askerKey{}).(Asker)
	return asker
}

type scopeKey struct{}

// ScopeOf returns the context's uninstall scope. A registrant that stops several processes at once reads it to stop only the processes in
// the scope. It is empty outside an uninstall.
func ScopeOf(ctx context.Context) Scope {
	scope, _ := ctx.Value(scopeKey{}).(Scope)
	return scope
}

// reviewKeep is how long a reviewed plan stays available for the run that confirms it.
const reviewKeep = time.Hour

// review is a plan a window showed the user, kept so the run can prove it removes what the user reviewed.
type review struct {
	plan Plan
	at   time.Time
}

// Uninstall removes icebath from this computer and collects what each feature left on it.
type Uninstall struct {
	Registry
	config   *config.Config
	profiles ProfileStore

	mu sync.Mutex
	// running is true while an uninstall runs in this process.
	running bool
	// reviews holds the latest plan each window reviewed for each scope, by window id and scope.
	reviews map[string]review
	// end ends this process. It is nil until Ending sets it.
	end func()
	// held keeps the write ends of the cleanup pipes open until this process exits.
	held []*os.File
}

func New(cfg *config.Config, profiles ProfileStore) *Uninstall {
	uninstallconfig.Register(cfg)
	u := &Uninstall{config: cfg, profiles: profiles, reviews: map[string]review{}}
	u.Registry.host = u
	return u
}

// Register adds a registrant. A registry nested in the host reaches the host through Host.
func (u *Uninstall) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = u
	}
	u.Registry.Register(registrant)
}

// Ending sets how this process ends itself. It ends after an uninstall that removed the program or every profile's data sent its account
// to a window in another process.
func (u *Uninstall) Ending(end func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.end = end
}
