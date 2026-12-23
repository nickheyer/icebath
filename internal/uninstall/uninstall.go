// Package uninstall removes the icebath binary, installation artifacts, and profile data using registered feature cleaners.
package uninstall

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	uninstallconfig "github.com/lotekrelay/icebath/v2/internal/uninstall/config"
	"github.com/lotekrelay/icebath/v2/pkg/registry"
)

// DefaultProfile is the built-in profile name that cannot be deleted.
const DefaultProfile = "default"

// NormalizeProfile returns the canonical lower-case profile name.
func NormalizeProfile(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("Profile name is required.")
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

// Part identifies which uninstall scopes remove a leftover item.
type Part uint8

const (
	// Program covers the binary and installation/runtime artifacts.
	Program Part = 1 << iota
	// Data covers profile data, or all profile data when Profile is empty.
	Data
)

// Leftover describes an external item created by a feature for uninstall planning and execution.
type Leftover struct {
	// Title is a short noun phrase, and Where is its path, name, or address.
	Title, Where string
	Part         Part
	// Profile is the owning profile name, or empty for installation-wide items.
	Profile string
	// Runs marks active processes, containers, or sandboxes that must be stopped first.
	Runs bool
	// Kept is a 5-10 word reason why an item is always preserved, ending with the manual removal command if one exists.
	Kept string
	// Paths lists files and directories to delete after Remove succeeds, without following root symlinks. Locked paths are deferred to
	// post-exit cleanup, and empty icebath parent directories are pruned.
	Paths []string
	// Again marks paths that a running icebath process may recreate (such as a shared cache) so post-exit cleanup removes them twice.
	Again bool
	// Remove stops or removes the item (nil if deleting Paths is sufficient).
	Remove func(ctx context.Context) error
	// Ends marks an item whose removal stops this process, such as the service that runs this server, so it is removed after
	// everything else, once the summary was sent.
	Ends bool
}

// Registrant reports installation artifacts for one feature.
type Registrant interface {
	// Leftovers inspects feature state quickly without modifying disk, returning a Kept reason for any item that cannot be checked.
	Leftovers(ctx context.Context, cfg *config.Config) []Leftover
}

// Teller provides post-uninstall notes for the user, such as reinstallation steps.
type Teller interface {
	Told(scope Scope) []string
}

// Leftovers is a static list of items.
type Leftovers []Leftover

func (l Leftovers) Leftovers(context.Context, *config.Config) []Leftover { return l }

// Registry collects registrants, and plugin registries nest under the host registry.
type Registry struct {
	registrants registry.List[Registrant]
	// host points to the parent Uninstall instance (nil on the root registry).
	host *Uninstall
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host returns the parent Uninstall instance.
func (r *Registry) Host() *Uninstall {
	return r.host
}

// Leftovers queries all registrants concurrently and returns their items in registration order.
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

// told collects post-uninstall notes from all Teller registrants in registration order.
func (r *Registry) told(scope Scope) []string {
	var out []string
	for _, registrant := range r.all() {
		if teller, ok := registrant.(Teller); ok {
			out = append(out, teller.Told(scope)...)
		}
	}
	return out
}

// all flattens nested registries into a single registrant slice.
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

// Asker identifies the window requesting an uninstall by ID, local PID, and start time so the process is spared during uninstall and
// waited on by post-exit cleanup.
type Asker struct {
	Window string
	Pid    int
	Start  int64
	// Profile confines a caller with a profile-scoped ticket to that profile's data; empty reaches the whole installation.
	Profile string
}

// refuses returns why a confined asker cannot run scope: removing the program or every profile's data reaches all profiles, and a
// named profile must be the asker's own.
func (a Asker) refuses(scope Scope) error {
	if a.Profile == "" {
		return nil
	}
	switch {
	case scope.program():
		return Refused("This connection's ticket is for profile " + a.Profile + ", so it cannot remove the icebath program, which every " +
			"profile uses.")
	case scope.All:
		return Refused("This connection's ticket is for profile " + a.Profile + ", so it cannot remove the data of every profile.")
	}
	for _, name := range scope.Profiles {
		if name != a.Profile {
			return Refused("This connection's ticket is for profile " + a.Profile + ", not " + name + ".")
		}
	}
	return nil
}

type askerKey struct{}

// Asking attaches the requesting window metadata to ctx.
func Asking(ctx context.Context, asker Asker) context.Context {
	return context.WithValue(ctx, askerKey{}, asker)
}

// AskerOf returns the requesting window metadata from ctx.
func AskerOf(ctx context.Context) Asker {
	asker, _ := ctx.Value(askerKey{}).(Asker)
	return asker
}

type scopeKey struct{}

// ScopeOf returns the active uninstall scope from ctx so multi-process registrants only stop processes in scope.
func ScopeOf(ctx context.Context) Scope {
	scope, _ := ctx.Value(scopeKey{}).(Scope)
	return scope
}

// reviewKeep is how long a reviewed plan stays valid for confirmation.
const reviewKeep = time.Hour

// review caches a plan shown to the user so Run can verify no changes occurred.
type review struct {
	plan Plan
	at   time.Time
}

// Uninstall coordinates planning, execution, and cleanup for icebath uninstallation.
type Uninstall struct {
	Registry
	config   *config.Config
	profiles ProfileStore

	mu sync.Mutex
	// running is true while an uninstall runs in this process.
	running bool
	// reviews maps window ID and scope to the most recent reviewed plan.
	reviews map[string]review
	// end terminates this process (set via Ending).
	end func()
	// hold runs work under the cross-process profile hold for names (handed over by the kernel), or nil.
	hold func(names []string, window string, work func() error) (int, error)
	// held keeps post-exit cleanup pipe write ends open until process exit.
	held []*os.File
}

func New(cfg *config.Config, profiles ProfileStore) *Uninstall {
	uninstallconfig.Register(cfg)
	u := &Uninstall{config: cfg, profiles: profiles, reviews: map[string]review{}}
	u.Registry.host = u
	return u
}

// Register adds a registrant or nested registry.
func (u *Uninstall) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = u
	}
	u.Registry.Register(registrant)
}

// Holding hands over the profile hold that data wipes run under: it refuses through every profile holder (a running backup, live
// work), stops the profiles' work in every process, runs work, and lets the processes go on.
func (u *Uninstall) Holding(hold func(names []string, window string, work func() error) (int, error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hold = hold
}

// holding runs work under the profile hold for names, or directly when no hold was handed over.
func (u *Uninstall) holding(names []string, window string, work func() error) error {
	u.mu.Lock()
	hold := u.hold
	u.mu.Unlock()
	if hold == nil || len(names) == 0 {
		return work()
	}
	_, err := hold(names, window, work)
	return err
}

// Ending sets the shutdown callback invoked after sending an uninstall summary to a remote window when the program or all data was removed.
func (u *Uninstall) Ending(end func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.end = end
}
