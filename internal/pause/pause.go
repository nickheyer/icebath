// Package pause is the emergency stop of icebath: a stop a person puts in force over everything or over one profile, under which nothing
// starts work on its own. It is kept on disk, so it outlives a restart and holds in every icebath of the settings folder within seconds,
// with who put it in force, when and why. The host names no feature: each feature that starts work registers what it holds and how it
// takes it up again, stops what it has going as a stop comes into force, and asks the host before it starts work
package pause

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	pauseconfig "github.com/nickheyer/icebath/v2/internal/pause/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File a stop in force is kept in: in the settings folder every profile shares for a stop of everything, in a profile's folder for a stop
// of that profile
const file = "paused.json"

// How long a stop read from its file stands before the file is read again, so a stop put in force or lifted in another icebath holds here
// within a second of it
const fresh = time.Second

// watchEvery is how often the watch looks at the stop files unless the system's watch on them is trusted.
const watchEvery = 2 * time.Second

// watchFloor is how often the watch reads the stops even though the settings folder did not change, unless the system's watch is trusted.
// That catches a stop that no icebath announced: a file that someone put into a profile's folder by hand, or an announcement that failed.
const watchFloor = 30 * time.Second

// Names of the files told makes and removes in the settings folder, and how old one left by a process that ended between the two must be
// for a watch to remove it
const (
	toldPattern = ".paused-*"
	toldLeft    = time.Minute
)

// Word that names every profile as the scope of a stop
const Everything = "all"

// A stop in force
type Stop struct {
	// Profile it holds, empty for a stop of every profile
	Profile string `json:"profile,omitempty"`
	// Who put it in force, as a person reads it, such as "you in the app" or "Alice on Telegram"; empty when not known
	By string    `json:"by,omitempty"`
	At time.Time `json:"at"`
	// Why, as the person who put it in force gave it; empty for none
	Reason string `json:"reason,omitempty"`
}

// What the stop holds, as a person reads it: icebath, or the profile of the name
func (s Stop) Scope() string {
	if s.Profile == "" {
		return "icebath"
	}
	return "the profile " + s.Profile
}

// Who put the stop in force and since when, with why, a phrase that follows "paused": "by Alice on Telegram since 14:02, for a deploy"
func (s Stop) Since() string {
	var parts []string
	if s.By != "" {
		parts = append(parts, "by "+s.By)
	}
	if !s.At.IsZero() {
		at := s.At.Local()
		when := at.Format("15:04")
		if y, m, d := at.Date(); y != time.Now().Year() || m != time.Now().Month() || d != time.Now().Day() {
			when = at.Format("2 Jan 15:04")
		}
		parts = append(parts, "since "+when)
	}
	said := strings.Join(parts, " ")
	if s.Reason != "" {
		said = strings.TrimSpace(said + ", for " + s.Reason)
	}
	return said
}

// What a person who wrote to icebath while the stop holds is told, a sentence or two
func (s Stop) Notice() string {
	said := "⏸️ " + strs.Capital(s.Scope()) + " is paused"
	if since := s.Since(); since != "" {
		said += " " + since
	}
	return said + ". Nothing starts on its own and no message is passed on until /unpause lifts it."
}

// What a person who put the stop in force is told: what is paused and why, and what of the work going on was stopped; or, for a stop
// that was in force already, since when
func Engaged(stop Stop, already, interrupted bool) string {
	if already {
		return strs.Capital(stop.Scope()) + " is paused already, " + stop.Since() + ". /unpause lifts it."
	}
	said := "⏸️ " + strs.Capital(stop.Scope()) + " is paused"
	if stop.Reason != "" {
		said += ", for " + stop.Reason
	}
	said += ". Nothing starts on its own and no message of a chat app is passed on"
	if interrupted {
		said += ", and the replies and runs going on were stopped"
	}
	return said + ". Jobs, webhooks, loops and the other work due meanwhile are held, and taken up once /unpause lifts it."
}

// What a person who lifted stops is told: what runs again, and the stop that still holds when one does
func Lifted(lifted []Stop, still Stop, held bool) string {
	if len(lifted) == 0 {
		if held {
			return "That stop is not in force, though " + still.Scope() + " is paused " + still.Since() + "."
		}
		return "Nothing is paused here."
	}
	var names []string
	for _, stop := range lifted {
		names = append(names, stop.Scope())
	}
	said := "▶️ " + strs.Capital(strs.And(names)) + " runs again: the work held is taken up now."
	if held {
		said += " " + strs.Capital(still.Scope()) + " is still paused, " + still.Since() + "."
	}
	return said
}

// One kind of work a feature holds while a stop is in force, as a person reads it
type Hold struct {
	// What is held, such as "Scheduled jobs" or "Messages of chat apps"
	Title string
	// What becomes of it while it is held and once the stop is lifted, a sentence: "Jobs due meanwhile run late or are skipped as each job's
	// catch-up says."
	Resume string
	// How many of it wait now, -1 when they are not counted
	Waiting int
}

// A feature that starts work on its own, such as a scheduler, a listener or the agent's replies: what of it a stop holds
type Registrant interface {
	// What the feature holds of the profile of the settings while a stop is in force, each kind of work it starts on its own; read quickly
	Holds(cfg *config.Config) []Hold
}

// Registrant whose work goes on when a stop comes into force, which it stops, as the replies of the agent and the runs of the runner
type Halter interface {
	// Stops what the feature has going of the profile the stop holds, every profile's for a stop of everything, the stop said as why; how
	// many things it stopped. Returns at once, what it stopped ending on its own
	Halt(ctx context.Context, stop Stop) int
}

// Registrant that takes up what it held once a stop is lifted, such as the events a listener kept meanwhile
type Resumer interface {
	// Takes up what the feature held of the profile the lifted stop held, every profile's for one of everything that no other stop holds
	// still; the feature asks the host of any profile it is not sure of
	Resume(ctx context.Context, lifted Stop)
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Pause
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which a plugin asks whether its work is held
func (r *Registry) Host() *Pause {
	return r.host
}

// What every registrant holds of the profile of the settings, in the order they were registered
func (r *Registry) Holds(cfg *config.Config) []Hold {
	var holds []Hold
	for _, registrant := range r.registrants {
		holds = append(holds, registrant.Holds(cfg)...)
	}
	return holds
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

// The emergency stop of every icebath of the settings folder
type Pause struct {
	Registry
	config *config.Config

	// Held while a stop is written or lifted here and acted on, and while the watch acts on the stops, so the watch never acts on a stop
	// between its writing here and this process's own acting on it, whose count of what it stopped is said to the person who put it in force
	settling sync.Mutex

	mu sync.Mutex
	// Stops as their files were read last, by the path of the file, with when they were read
	read map[string]reading
	// Stops this process acted on as they came into force, by the profile each holds, empty for everything
	acted map[string]Stop
	// What is told of each stop as it comes into force and as it is lifted, nil until monitoring hands its function over
	tell func(stop Stop, on bool)
	// changes holds the channels told as a stop comes into force or is lifted (Changes)
	changes map[chan struct{}]bool
}

// Changes returns a channel told each time a stop comes into force or is lifted, until stop is called.
func (p *Pause) Changes() (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	p.mu.Lock()
	if p.changes == nil {
		p.changes = map[chan struct{}]bool{}
	}
	p.changes[changed] = true
	p.mu.Unlock()
	return changed, func() {
		p.mu.Lock()
		delete(p.changes, changed)
		p.mu.Unlock()
	}
}

// A stop as its file was read: whether it is in force, and when the file was read
type reading struct {
	stop Stop
	held bool
	at   time.Time
}

func New(cfg *config.Config) *Pause {
	p := &Pause{config: cfg, read: map[string]reading{}, acted: map[string]Stop{}}
	pauseconfig.Register(cfg)
	return p
}

// Adds a registrant; a registry nested in the host reaches the host through Host
func (p *Pause) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}

// Hands over what is told of each stop as it comes into force and as it is lifted in this process, such as the monitoring of icebath
func (p *Pause) Telling(tell func(stop Stop, on bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tell = tell
}

// File the stop of the profile is kept in, the one of everything for no profile
func (p *Pause) path(profile string) string {
	if profile == "" {
		return filepath.Join(p.config.Dir(), file)
	}
	return filepath.Join(p.config.ProfileDir(profile), file)
}

// The stop kept in the file and whether one is in force, read again once what was read of it is older than a second. A file that is there
// and does not read is a stop all the same, as is one that can't be looked at, so a stop is never lost to a broken file
func (p *Pause) stop(profile string) (Stop, bool) {
	path := p.path(profile)
	p.mu.Lock()
	kept, ok := p.read[path]
	p.mu.Unlock()
	if ok && time.Since(kept.at) < fresh {
		return kept.stop, kept.held
	}
	stop, held := readStop(path, profile)
	p.mu.Lock()
	p.read[path] = reading{stop: stop, held: held, at: time.Now()}
	p.mu.Unlock()
	return stop, held
}

// The stop of the file, false when there is none
func readStop(path, profile string) (Stop, bool) {
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Stop{}, false
	case err != nil:
		log.Warn().Str("path", path).Err(err).Msg("The file of a stop of icebath could not be read, so the stop is taken to hold")
		return Stop{Profile: profile}, true
	}
	var stop Stop
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &stop); err != nil {
		log.Warn().Str("path", path).Err(err).Msg("The file of a stop of icebath does not read, so the stop is taken to hold")
	}
	stop.Profile = profile
	return stop, true
}

// Forgets what was read of the file, so the next look reads it
func (p *Pause) forget(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.read, path)
}

// Forgets what was read of every file, so the watch acts on the files as they are now and not on a reading taken before what changed them
func (p *Pause) forgetAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.read)
}

// The stop holding the profile's work, checking the stop of everything first; false when none does. An empty profile checks only the stop
// of everything
func (p *Pause) Paused(profile string) (Stop, bool) {
	if stop, held := p.stop(""); held || profile == "" {
		return stop, held
	}
	return p.stop(profile)
}

// What holds the work of the profile, the notice of its stop; empty while nothing holds it
func (p *Pause) Held(profile string) string {
	if stop, held := p.Paused(profile); held {
		return stop.Notice()
	}
	return ""
}

// Every stop in force: the one of everything, then those of profiles by name
func (p *Pause) Stops() []Stop {
	var stops []Stop
	if stop, held := p.stop(""); held {
		stops = append(stops, stop)
	}
	found, _ := filepath.Glob(filepath.Join(p.config.ProfileDir("*"), file))
	slices.Sort(found)
	for _, path := range found {
		if stop, held := p.stop(filepath.Base(filepath.Dir(path))); held {
			stops = append(stops, stop)
		}
	}
	return stops
}

// The profile a scope word names, empty for everything: all, or a profile by its name with or without an at sign before it; an error a
// person reads for a profile there is not
func (p *Pause) Scope(word string) (string, error) {
	word = strings.TrimPrefix(strings.TrimSpace(word), "@")
	if word == "" || strings.EqualFold(word, Everything) {
		return "", nil
	}
	if !p.config.Exists(word) {
		return "", fmt.Errorf("There is no profile named %s. Pause one of your profiles, or all of icebath.", word)
	}
	return word, nil
}

// Puts a stop in force over the profile, over everything for none, by who and for why as a person reads them: what holds from now on,
// whether a stop of the scope was in force already, whose time it keeps while it takes the new words, and how many things going on it
// stopped, as the settings of the profile it holds say whether it stops them. Every icebath of the settings folder holds it within seconds,
// and this one at once
func (p *Pause) Engage(ctx context.Context, profile, by, reason string) (Stop, bool, int, error) {
	if profile != "" && !p.config.Exists(profile) {
		return Stop{}, false, 0, fmt.Errorf("There is no profile named %s, so nothing was paused.", profile)
	}
	p.settling.Lock()
	defer p.settling.Unlock()
	stop := Stop{Profile: profile, By: strings.TrimSpace(by), At: time.Now(), Reason: strings.TrimSpace(reason)}
	before, already := p.stop(profile)
	if already {
		if stop.Reason == "" && stop.By == before.By {
			return before, true, 0, nil
		}
		stop.At = before.At
	}
	data, err := json.MarshalIndent(stop, "", "  ")
	if err != nil {
		return Stop{}, false, 0, err
	}
	path := p.path(profile)
	if err := fsx.Write(path, append(data, '\n'), 0o600); err != nil {
		return Stop{}, false, 0, fmt.Errorf("The stop could not be kept in %s, so nothing was paused: %v.", path, err)
	}
	p.forget(path)
	if profile != "" {
		p.told()
	}
	stopped := p.acting(context.WithoutCancel(ctx))
	return stop, already, stopped, nil
}

// Lifts the stops of the scopes, each a profile or empty for the stop of everything: those that were in force, which every icebath of the
// settings folder lets go of within seconds and this one at once
func (p *Pause) Lift(ctx context.Context, scopes ...string) ([]Stop, error) {
	p.settling.Lock()
	defer p.settling.Unlock()
	var lifted []Stop
	var errs []error
	for _, profile := range scopes {
		stop, held := p.stop(profile)
		if !held {
			continue
		}
		path := p.path(profile)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("The stop of %s could not be lifted: %v.", stop.Scope(), err))
			continue
		}
		p.forget(path)
		lifted = append(lifted, stop)
		if profile != "" {
			p.told()
		}
	}
	p.acting(context.WithoutCancel(ctx))
	return lifted, errors.Join(errs...)
}

// Has the watch of every icebath of the settings folder read the stops again: the stop of everything is made and removed in the settings
// folder itself, which changes it, and a stop of a profile in the profile's folder, so a file is made and removed in the settings folder
// too. Two icebaths telling at once make two files of their own names; one left by a process that ended between the two is removed by the
// next watch to start or to read the stops whole
func (p *Pause) told() {
	f, err := os.CreateTemp(p.config.Dir(), toldPattern)
	if err != nil {
		log.Warn().Err(err).Msg("The other icebaths could not be told of a stop of a profile at once; they hold it as their work starts " +
			"and stop what runs within half a minute")
		return
	}
	f.Close()
	os.Remove(f.Name())
}

// Removes the files told left in the settings folder as its process ended between making and removing them; one younger than toldLeft
// may be another icebath's telling under way and is left to it
func (p *Pause) leftTold() {
	found, _ := filepath.Glob(filepath.Join(p.config.Dir(), toldPattern))
	for _, path := range found {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > toldLeft {
			os.Remove(path)
		}
	}
}

// Watch acts on stops that another icebath puts in force or lifts, until the context ends.
// It reads the stop files when the system reports a change to one (fsx.Watch).
// Unless that watch is trusted (fsx.Watch.Trusted), for example on a share, and until the watch has passed its proof in this process,
// it also looks every watchEvery. While a stop is in force here, each such look reads the stops. While none is, a look is one stat on the settings folder,
// and the stops are read only when the folder changed, when it changed too recently for its version to show a further change
// (fsx.Settled), and every watchFloor regardless.
// Every read takes the files fresh from disk.
func (p *Pause) Watch(ctx context.Context) error {
	p.leftTold()
	// The stop files are watched, and also checked every watchEvery unless the watch is trusted
	watch := fsx.NewWatch()
	defer watch.Close()
	seen, trusted, whole, told := "", false, time.Now(), true
	for {
		p.mu.Lock()
		holding := len(p.acted) > 0
		p.mu.Unlock()
		stamp, settled := fsx.Settled(p.config.Dir())
		floor := !watch.Trusted() && time.Since(whole) >= watchFloor
		if told || stamp != seen || !trusted || holding || floor {
			seen, trusted, whole = stamp, settled, time.Now()
			if floor || told {
				p.leftTold()
			}
			p.forgetAll()
			p.settle(ctx)
		}
		// A profile made since is watched from now on, and its stops read once more for what came before its watch
		if told = watch.Set(p.watched()...); told {
			continue
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(watchEvery)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
			told = true
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// watched returns the files of the stops: everything's, each profile's, and the folder of the profiles for one made later.
func (p *Pause) watched() []string {
	paths := []string{p.path(""), p.config.ProfileDir("")}
	found, _ := filepath.Glob(p.config.ProfileDir("*"))
	for _, dir := range found {
		paths = append(paths, filepath.Join(dir, file))
	}
	return paths
}

// Acts on what changed since this process last looked, as acting does; how many things going on the stops that came into force stopped
func (p *Pause) settle(ctx context.Context) int {
	p.settling.Lock()
	defer p.settling.Unlock()
	return p.acting(ctx)
}

// Acts on what changed since this process last looked, the settling lock held: a stop that came into force stops the work going on of its
// scope, as the settings of its profile say, and a stop lifted has the work it held taken up; each told as it changes. How many things
// going on the stops that came into force stopped
func (p *Pause) acting(ctx context.Context) int {
	now := map[string]Stop{}
	for _, stop := range p.Stops() {
		now[stop.Profile] = stop
	}
	p.mu.Lock()
	var came, went []Stop
	for scope, stop := range now {
		if was, ok := p.acted[scope]; !ok || !was.At.Equal(stop.At) {
			came = append(came, stop)
		}
		p.acted[scope] = stop
	}
	for scope, stop := range p.acted {
		if _, ok := now[scope]; !ok {
			went = append(went, stop)
			delete(p.acted, scope)
		}
	}
	tell := p.tell
	if len(came)+len(went) > 0 {
		for changed := range p.changes {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}
	p.mu.Unlock()
	stopped := 0
	for _, stop := range came {
		log.Warn().Str("scope", stop.Scope()).Str("by", stop.By).Str("reason", stop.Reason).Msg("icebath is paused: nothing starts on its own")
		if tell != nil {
			tell(stop, true)
		}
		if p.settingsOf(stop).GetBool(pauseconfig.Interrupt) {
			for _, registrant := range p.all() {
				if halter, ok := registrant.(Halter); ok {
					stopped += halter.Halt(ctx, stop)
				}
			}
		}
	}
	for _, stop := range went {
		log.Info().Str("scope", stop.Scope()).Msg("A stop of icebath was lifted, so the work it held is taken up")
		if tell != nil {
			tell(stop, false)
		}
		for _, registrant := range p.all() {
			if resumer, ok := registrant.(Resumer); ok {
				resumer.Resume(context.WithoutCancel(ctx), stop)
			}
		}
	}
	return stopped
}

// Settings of the profile the stop holds, those of this process for a stop of everything
func (p *Pause) settingsOf(stop Stop) *config.Config {
	if stop.Profile == "" {
		return p.config
	}
	return p.config.In(stop.Profile)
}
