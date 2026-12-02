// Removing icebath from the computer it runs on: what installing and running it put there, the data of its profiles, or both. Each
// feature says what it left outside the folders of the profiles through a registrant, and the host stops, removes and accounts for it
package uninstall

import (
	"context"
	"os"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	uninstallconfig "github.com/nickheyer/icebath/v2/internal/uninstall/config"
)

// Part of icebath a leftover belongs to, which decides the uninstalls that remove it; a leftover may belong to both
type Part uint8

const (
	// What installing and running icebath put on the computer, which goes when the program goes
	Program Part = 1 << iota
	// What icebath keeps of a profile, or of every profile when the leftover names none, which goes with that data
	Data
)

// One thing a feature left on the computer outside the folders of the profiles, which an uninstall stops or removes, or says why it stays
type Leftover struct {
	// What it is and where, as a person reads them, such as Sandbox container and its name, or Line adding icebath to PATH and the file
	Title, Where string
	Part         Part
	// Profile it is of, empty for one of the whole installation
	Profile string
	// It runs, such as a process, a container or a sandbox in the cloud: stopped before anything is removed
	Runs bool
	// Why it stays whatever the uninstall, empty when it goes, such as a program a package manager owns with the command that removes it
	Kept string
	// Files and folders the host removes once Remove ran, never through a link at their root; one a running program holds is removed once
	// this process ended. Empty folders of icebath above them go too
	Paths []string
	// Stops or removes it, nil for one whose Paths are all there is
	Remove func(ctx context.Context) error
}

type Registrant interface {
	// What the registrant left on this computer, read without changing anything and quickly, a command it asks kept to a few seconds.
	// What could not be looked at is a leftover whose Kept says so
	Leftovers(ctx context.Context, cfg *config.Config) []Leftover
}

// Registrant with words for the person once an uninstall of the scope ended, such as how to install icebath again
type Teller interface {
	Told(scope Scope) []string
}

// Leftovers fixed once they are registered
type Leftovers []Leftover

func (l Leftovers) Leftovers(context.Context, *config.Config) []Leftover { return l }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Uninstall
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the uninstall of this process
func (r *Registry) Host() *Uninstall {
	return r.host
}

// What every registrant left, in the order they were registered, each registrant read beside the others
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

// Words every registrant that has some says once an uninstall of the scope ended, in the order they were registered
func (r *Registry) told(scope Scope) []string {
	var out []string
	for _, registrant := range r.all() {
		if teller, ok := registrant.(Teller); ok {
			out = append(out, teller.Told(scope)...)
		}
	}
	return out
}

// Every registrant, those of nested registries in their place
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Window that asked for an uninstall: its id, and its process with the start time that proves it when that process runs on this computer.
// Its process is spared until the person leaves the account, and what waits for this process to end waits for it too
type Asker struct {
	Window string
	Pid    int
	Start  int64
}

type askerKey struct{}

// Context of the work of an uninstall the window asked for
func Asking(ctx context.Context, asker Asker) context.Context {
	return context.WithValue(ctx, askerKey{}, asker)
}

// Window that asked for the uninstall the context is of, none for an uninstall nobody asked from a window
func AskerOf(ctx context.Context) Asker {
	asker, _ := ctx.Value(askerKey{}).(Asker)
	return asker
}

type scopeKey struct{}

// Scope of the uninstall whose leftovers are read with the context, which a registrant that stops several things at once reads to stop
// only those the scope takes; none outside an uninstall
func ScopeOf(ctx context.Context) Scope {
	scope, _ := ctx.Value(scopeKey{}).(Scope)
	return scope
}

// The removal of icebath from this computer, and what each feature left on it
type Uninstall struct {
	Registry
	config   *config.Config
	profiles *profile.Profiles

	mu sync.Mutex
	// An uninstall runs in this process now
	running bool
	// Ends this process, nil until Ending hands it over
	end func()
	// Write ends of the pipes of what finishes once this process ended, held open until it ends
	held []*os.File
}

func New(cfg *config.Config, profiles *profile.Profiles) *Uninstall {
	uninstallconfig.Register(cfg)
	return &Uninstall{config: cfg, profiles: profiles}
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (u *Uninstall) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = u
	}
	u.Registry.Register(registrant)
}

// Hands over how this process ends itself, which it does once an uninstall that took the program or every profile's data told its account
// to a window of another process
func (u *Uninstall) Ending(end func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.end = end
}
