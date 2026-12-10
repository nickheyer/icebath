package runtimes

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The ladder of starts after a runtime ended on its own, the runner's: never sooner than a second after the last start, each wait twice the
// one before up to a minute, starting over once a runtime ran ten seconds
const (
	firstWait   = time.Second
	longestWait = time.Minute
	healthyRun  = 10 * time.Second
)

// Failures a host keeps to show, the newest last, and the longest a runtime is given to close its sessions and plugins as it is stopped,
// within what its stop is given
const (
	keptFailures = 20
	shutdownWait = 15 * time.Second
)

// Names of the happenings the runtimes tell Monitoring of
const (
	HappeningExited   = "icebath.nemorelay.exited"
	HappeningRefused  = "icebath.nemorelay.refused"
	HappeningFallback = "icebath.nemorelay.fallback"
)

// How the runtime of a profile stands
type Phase string

const (
	// Relay is off for the profile, or icebath has not needed its runtime yet
	Stopped Phase = "stopped"
	// Its Python set is being installed
	Installing Phase = "installing"
	// The interpreter is starting and the plugins are being activated
	Starting Phase = "starting"
	Running  Phase = "running"
	// It ended on its own and starts again once the ladder says
	Waiting Phase = "waiting"
	// It can't start until something changes: the set is not installed and may not be, or the runtime refused
	Broken Phase = "broken"
)

// One thing that went wrong with a runtime, as its screen and the doctor show it
type Failure struct {
	At   time.Time
	What string
}

// Counts of what a runtime did since this icebath started
type Counts struct {
	Starts, Exits             int
	Tools, Models, Streams    int
	Refusals, Fallbacks, Lost int
}

// The NeMo Relay runtimes of the profiles this icebath runs sessions of: one host each, started on the first need of a profile with Relay on
// and kept while icebath runs
type Runtimes struct {
	config   *config.Config
	packages *packages.Registry
	terminal *terminal.Registry
	mu       sync.Mutex
	hosts    map[string]*Host
	ended    bool
	// Tells Monitoring of what happened, nil while nothing listens
	told func(event monitoring.Event)
}

func New(cfg *config.Config, pk *packages.Registry, tm *terminal.Registry) *Runtimes {
	return &Runtimes{config: cfg, packages: pk, terminal: tm, hosts: map[string]*Host{}}
}

// Hands over what tells Monitoring of the runtimes ending, plugins refusing calls and calls going on without Relay
func (r *Runtimes) Telling(tell func(event monitoring.Event)) {
	r.mu.Lock()
	r.told = tell
	r.mu.Unlock()
}

// Whether Relay runs for the profile of the settings: turned on, and not in safe mode, which leaves every plugin out
func On(cfg *config.Config) bool {
	return cfg != nil && cfg.GetBool(nemorelayconfig.Enabled) && !cfg.GetBool(launchconfig.SafeMode)
}

// Whether icebath is ending, after which no runtime starts
func (r *Runtimes) over() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ended
}

// Host of the profile of the settings, made when missing. nil while Relay is off for it or icebath is ending
func (r *Runtimes) Of(cfg *config.Config) *Host {
	if !On(cfg) {
		return nil
	}
	return r.Host(cfg.Profile())
}

// Host of the profile, made when missing whether Relay is on for it or not. nil once icebath is ending
func (r *Runtimes) Host(profile string) *Host {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return nil
	}
	h := r.hosts[profile]
	if h == nil {
		h = &Host{runtimes: r, Profile: profile, phase: Stopped, since: time.Now(), sessions: map[string]*session{}, flights: map[string]*flight{},
			skipped: map[string]bool{}, said: map[string]bool{}}
		r.hosts[profile] = h
	}
	return h
}

// Hosts made so far, by profile
func (r *Runtimes) Hosts() []*Host {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Host, 0, len(r.hosts))
	for _, h := range r.hosts {
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b *Host) int { return strings.Compare(a.Profile, b.Profile) })
	return out
}

// Settings of a profile
func (r *Runtimes) settings(profile string) *config.Config {
	return r.config.In(profile)
}

// Interpreter of the Python set of the runtime, false while it is not installed
func (r *Runtimes) Python() (string, bool) {
	pm := r.packages.Host()
	if pm == nil {
		return "", false
	}
	return pm.ExtraPython(nemorelayconfig.Extra)
}

// Ends every runtime as icebath ends: each closes its sessions' scopes, flushes and closes its plugins within the time given, then ends
func (r *Runtimes) Close(ctx context.Context) {
	r.mu.Lock()
	r.ended = true
	hosts := make([]*Host, 0, len(r.hosts))
	for _, h := range r.hosts {
		hosts = append(hosts, h)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Go(func() { h.Stop(ctx, "icebath is ending") })
	}
	wg.Wait()
}

// One look at the runtimes: the runtime of a profile that turned Relay off since it started is stopped, its sessions' scopes closed
func (r *Runtimes) Tend(ctx context.Context) {
	for _, h := range r.Hosts() {
		if !On(h.settings()) && h.alive() != nil {
			h.Stop(ctx, "Relay was turned off for the profile")
		}
	}
}

// Tells Monitoring of something that happened, when it listens
func (r *Runtimes) tell(event monitoring.Event) {
	r.mu.Lock()
	tell := r.told
	r.mu.Unlock()
	if tell != nil {
		tell(event)
	}
}

// The runtime of one profile: the interpreter running the bridge, the plugins it activated, and what icebath keeps of the sessions it
// opened in it
type Host struct {
	runtimes *Runtimes
	Profile  string

	mu sync.Mutex
	// The runtime running now, nil while none does, and the count of runtimes started, which a session opened in an earlier one is told
	// apart by
	child      *bridge.Child
	generation int
	phase      Phase
	why        string
	since      time.Time
	// A start under way, closed once it ended
	starting chan struct{}
	// Wait before the next start after one ended on its own, the earliest next start, and when the last one began
	backoff   time.Duration
	next      time.Time
	startedAt time.Time
	// The start the ladder set after a runtime ended on its own, and the count of stops, which a start begun before one ends its runtime by
	restart *time.Timer
	stops   int
	// What the runtime said of itself and of its plugins, and the plugins input they were activated from
	hello     bridge.Hello
	activated bridge.Activated
	input     string
	// What icebath keeps of each session, the turns that run without Relay as another of their session runs, the managed calls under way
	sessions map[string]*session
	skipped  map[string]bool
	flights  map[string]*flight
	failures []Failure
	counts   Counts
	// What was said once already
	said map[string]bool
}

// How the runtime stands, read at once
type Standing struct {
	Profile    string
	Phase      Phase
	Why        string
	Since      time.Time
	PID        int
	Relay      string
	Python     string
	Plugins    bridge.Activated
	Sessions   int
	Counts     Counts
	Failures   []Failure
	NextStart  time.Time
	Generation int
	// The plugins file or the plugins kept off changed since the runtime started, which a restart applies
	Stale bool
}

// How the runtime stands
func (h *Host) Standing() Standing {
	stale := h.Stale()
	h.mu.Lock()
	defer h.mu.Unlock()
	out := Standing{Profile: h.Profile, Phase: h.phase, Why: h.why, Since: h.since, Relay: h.hello.Relay, Python: h.hello.Python, Plugins: h.activated,
		Counts: h.counts, Failures: slices.Clone(h.failures), NextStart: h.next, Generation: h.generation, Stale: stale}
	if h.child != nil {
		out.PID = h.child.PID()
	}
	for _, s := range h.sessions {
		if s.generation == h.generation && h.generation > 0 {
			out.Sessions++
		}
	}
	return out
}

// The end of what the runtime running now wrote to its standard error, empty while none runs
func (h *Host) Tail(lines int) string {
	h.mu.Lock()
	child := h.child
	h.mu.Unlock()
	if child == nil {
		return ""
	}
	return child.Tail(lines)
}

// Settings of the host's profile
func (h *Host) settings() *config.Config {
	return h.runtimes.settings(h.Profile)
}

// Keeps a failure for the screen and the doctor, said in the log
func (h *Host) fail(what string) {
	h.keep(what)
	log.Warn().Str("profile", h.Profile).Msg(what)
}

// Keeps a failure for the screen and the doctor, which a chat app may show: what the runtime and its plugins said in it masked as a log
// line is
func (h *Host) keep(what string) {
	what = redact.LogLine(redact.Logged(what))
	h.mu.Lock()
	h.failures = append(h.failures, Failure{At: time.Now(), What: what})
	if len(h.failures) > keptFailures {
		h.failures = h.failures[len(h.failures)-keptFailures:]
	}
	h.mu.Unlock()
}

// Says a failure once for the key, keeping it each time: whether it was said now
func (h *Host) once(key, what string) bool {
	h.mu.Lock()
	said := h.said[key]
	h.said[key] = true
	h.mu.Unlock()
	if said {
		h.keep(what)
		return false
	}
	h.fail(what)
	return true
}

// The runtime running now, started first when none does and none is under way, waiting for a start under way at most the time given;
// nil when none runs by then or Relay is off for the profile
func (h *Host) ready(ctx context.Context, wait time.Duration) *bridge.Child {
	if !On(h.settings()) || h.runtimes.over() {
		return nil
	}
	h.mu.Lock()
	if h.child != nil && h.child.Alive() {
		child := h.child
		h.mu.Unlock()
		return child
	}
	if h.starting == nil {
		if h.phase == Broken || time.Now().Before(h.next) {
			h.mu.Unlock()
			return nil
		}
		h.starting = make(chan struct{})
		go h.start(h.starting)
	}
	starting := h.starting
	h.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-starting:
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.child != nil && h.child.Alive() {
		return h.child
	}
	return nil
}

// Starts the runtime: its Python set installed when it is not, the bridge written into it, the interpreter started on it, the handshake
// checked and the profile's plugins activated
func (h *Host) start(done chan struct{}) {
	defer func() {
		h.mu.Lock()
		h.starting = nil
		h.mu.Unlock()
		close(done)
	}()
	ctx := context.Background()
	cfg := h.settings()
	h.mu.Lock()
	stops := h.stops
	h.mu.Unlock()
	h.phased(Starting, "")
	python, ok := h.runtimes.Python()
	if !ok {
		pm := h.runtimes.packages.Host()
		if pm == nil {
			h.broken("The package manager is not there to install the NeMo Relay runtime.")
			return
		}
		if reason, known := pm.ExtraUnsupported(nemorelayconfig.Extra); known && reason != "" {
			h.broken("NeMo Relay can't be installed on this computer: " + reason)
			return
		}
		h.phased(Installing, "")
		installed, err := pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, nil)
		if err != nil {
			h.broken("The NeMo Relay runtime could not be installed: " + strings.TrimSuffix(err.Error(), ".") + ".")
			return
		}
		python = installed
		h.phased(Starting, "")
	}
	child, err := h.launch(ctx, cfg, python)
	if stale, isStale := errors.AsType[*bridge.Stale](err); isStale {
		log.Info().Str("profile", h.Profile).Msgf("Writing the bridge of NeMo Relay again at %s", stale.Path)
		child, err = h.launch(ctx, cfg, python)
	}
	if err != nil {
		h.ended(err.Error())
		return
	}
	if child.Hello.Relay != nemorelayconfig.Version {
		child.Close()
		h.broken(fmt.Sprintf("NeMo Relay %s is installed and icebath runs %s. Install NeMo Relay again in /programs.", child.Hello.Relay,
			nemorelayconfig.Version))
		return
	}
	h.mu.Lock()
	// A stop, or icebath ending, while the runtime started ends it here, so none outlives what stopped it
	if h.stops != stops || h.runtimes.over() {
		h.mu.Unlock()
		child.Close()
		return
	}
	h.child, h.hello = child, child.Hello
	h.generation++
	h.startedAt = time.Now()
	h.counts.Starts++
	h.skipped = map[string]bool{}
	h.mu.Unlock()
	if refused := h.activate(ctx, cfg, child); refused != "" {
		h.mu.Lock()
		h.child = nil
		h.mu.Unlock()
		child.Close()
		h.broken(refused)
		return
	}
	h.phased(Running, "")
	go h.watch(child)
}

// Starts the interpreter on the bridge
func (h *Host) launch(ctx context.Context, cfg *config.Config, python string) (*bridge.Child, error) {
	tm := h.runtimes.terminal.Host()
	if tm == nil {
		return nil, errors.New("The terminal host is not there to start the NeMo Relay runtime.")
	}
	runtime := make([]byte, 16)
	rand.Read(runtime)
	return bridge.Start(ctx, tm, bridge.Launch{Python: python, Dir: cfg.ProfileDir(h.Profile), Env: tm.ChildEnv(cfg, nil),
		Log: LogPath(cfg), Config: cfg}, &callbacks{host: h}, bridge.Initialize{Profile: h.Profile, Schema: bridge.SchemaVersion,
		Runtime: hex.EncodeToString(runtime)})
}

// Activates the profile's plugins in the runtime as the settings name them, the input they were activated from kept
// A plugin kept off never reaches the runtime by any road icebath controls: the runtime reads a copy of the user's file without it in
// place of that file and of the user's, and is handed the components the files resolve to with it turned off, which holds whether Relay
// lays that list over the files or puts it in their place. What the runtime then reports it holds is checked against what is kept off: a
// runtime that holds one all the same is refused, its plugins closed and the runtime not used, the words of why given back. Empty when it
// may be used
func (h *Host) activate(ctx context.Context, cfg *config.Config, child *bridge.Child) string {
	plugins, input := Plugins(cfg)
	var activated bridge.Activated
	bounded, cancel := context.WithTimeout(ctx, cfg.GetDuration(nemorelayconfig.PluginTimeout))
	defer cancel()
	read := bridge.Validated{}
	if len(plugins.Off) > 0 {
		if err := child.Call(bounded, bridge.MethodValidate, bridge.Plugins{File: plugins.File}, &read); err != nil {
			read = bridge.Validated{}
		}
	}
	file, err := Copied(plugins.File, h.Profile, plugins.Off, read.Report)
	switch {
	case err != nil:
		activated = bridge.Activated{State: bridge.Failed, Failure: err.Error()}
	default:
		if err := child.Call(bounded, bridge.MethodActivate, bridge.Plugins{File: file, Off: plugins.Off}, &activated); err != nil {
			activated = bridge.Activated{State: bridge.Failed, Failure: err.Error()}
		}
	}
	h.mu.Lock()
	h.activated, h.input = activated, input
	h.mu.Unlock()
	switch activated.State {
	case bridge.Failed:
		h.fail("The NeMo Relay plugins of the profile could not be activated, so Relay records scopes without them: " + activated.Failure)
	case bridge.Foreign:
		h.fail("Another plugin host of NeMo Relay holds its configuration in the runtime, so the plugins of the profile were not activated: " +
			activated.Failure)
	case bridge.Refused:
		return Unused(activated, plugins.File)
	}
	return ""
}

// Why a runtime that holds plugins kept off for the profile is not used, naming them, where they come from and what to do
func Unused(activated bridge.Activated, file string) string {
	var names []string
	for _, plugin := range activated.Plugins {
		if plugin.State == bridge.HeldRefused {
			names = append(names, plugin.Name)
		}
	}
	from := strings.Join(activated.Report.Paths, ", ")
	if from == "" {
		from = file
	}
	return fmt.Sprintf("The NeMo Relay runtime holds %s although kept off for this profile, so it is not used and sessions go on without "+
		"Relay. The plugins files it read are %s. Take %s out of the file that names it, or let it run with /nemorelay run %s, then start "+
		"NeMo Relay again with /nemorelay restart.", strs.And(names), from, strs.And(names), strings.Join(names, " "))
}

// Whether what the plugins are activated from changed since the runtime started, which a restart applies
func (h *Host) Stale() bool {
	_, input := Plugins(h.settings())
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.child != nil && h.input != "" && input != h.input
}

// What the runtime activates the plugins from for the profile, and a fingerprint of it that changes when the bytes of the file or the
// plugins kept off do: the file's bytes, as a change within the tick of its clock with the same size keeps its time
func Plugins(cfg *config.Config) (bridge.Plugins, string) {
	file := PluginsFile(cfg)
	off := slices.Sorted(slices.Values(cfg.GetStringSlice(nemorelayconfig.Off)))
	input := file + "\x00" + strings.Join(off, ",")
	if sum, err := fsx.Digest(file); err == nil {
		input += "\x00" + sum
	}
	return bridge.Plugins{File: file, Off: off}, input
}

// PluginsFile returns the absolute path of the profile's plugins.toml.
func PluginsFile(cfg *config.Config) string {
	return cfg.GetPath(nemorelayconfig.PluginsFile)
}

// Log the runtime of the profile writes its standard error to
func LogPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", nemorelayconfig.LogName)
}

// Follows the runtime until it ends. One that ended on its own is said, told to Monitoring, and started again on the ladder
func (h *Host) watch(child *bridge.Child) {
	<-child.Done()
	h.mu.Lock()
	if h.child != child {
		h.mu.Unlock()
		return
	}
	h.child = nil
	stops := h.stops
	ran := time.Since(h.startedAt)
	if ran >= healthyRun {
		h.backoff = 0
	} else {
		h.backoff = min(max(firstWait, h.backoff*2), longestWait)
	}
	h.next = h.startedAt.Add(firstWait)
	if after := time.Now().Add(h.backoff); h.backoff > 0 && after.After(h.next) {
		h.next = after
	}
	next := h.next
	h.counts.Exits++
	h.mu.Unlock()
	said := child.Said()
	h.phased(Waiting, cmp.Or(said, "it ended"))
	h.fail("The NeMo Relay runtime ended, so sessions go on without it until it starts again: " + cmp.Or(said, "it said nothing") + ".")
	h.runtimes.tell(monitoring.Event{Name: HappeningExited, Cause: monitoring.Classify(said), Labels: map[string]string{"profile": h.Profile}})
	if On(h.settings()) {
		h.mu.Lock()
		if h.child == nil && h.stops == stops {
			h.restart = time.AfterFunc(time.Until(next), func() { h.ready(context.Background(), 0) })
		}
		h.mu.Unlock()
	}
}

// Ends the runtime: its sessions' scopes closed, its plugins flushed and closed within the time the context gives, the interpreter ended
func (h *Host) Stop(ctx context.Context, why string) {
	h.mu.Lock()
	child := h.child
	h.child = nil
	h.stops++
	if h.restart != nil {
		h.restart.Stop()
		h.restart = nil
	}
	h.mu.Unlock()
	if child != nil {
		bounded, cancel := context.WithTimeout(ctx, shutdownWait)
		if err := child.Call(bounded, bridge.MethodShutdown, map[string]any{}, nil); err != nil && child.Alive() {
			log.Warn().Str("profile", h.Profile).Err(err).Msg("The NeMo Relay runtime did not close its sessions and plugins in time")
		}
		cancel()
		child.Close()
	}
	h.phased(Stopped, why)
}

// Starts the runtime again from the first step, the ladder and a runtime that could not start forgotten
func (h *Host) Restart(ctx context.Context) error {
	h.Stop(ctx, "")
	h.mu.Lock()
	h.backoff, h.next = 0, time.Time{}
	h.phase, h.why = Stopped, ""
	h.said = map[string]bool{}
	h.mu.Unlock()
	if h.ready(ctx, h.settings().GetDuration(nemorelayconfig.PluginTimeout)) == nil {
		standing := h.Standing()
		return errors.New(cmp.Or(standing.Why, "The NeMo Relay runtime did not start in time."))
	}
	return nil
}

func (h *Host) phased(phase Phase, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.phase != phase {
		h.since = time.Now()
	}
	h.phase, h.why = phase, why
}

// The runtime could not start and starts again only once something changes, such as a person installing its set or restarting it
func (h *Host) broken(why string) {
	h.phased(Broken, why)
	h.once("broken:"+why, why)
}

// The runtime could not start this time and starts again on the ladder
func (h *Host) ended(why string) {
	h.mu.Lock()
	h.backoff = min(max(firstWait, h.backoff*2), longestWait)
	h.next = time.Now().Add(h.backoff)
	h.mu.Unlock()
	h.phased(Waiting, why)
	h.once("start:"+why, "The NeMo Relay runtime could not start, so sessions go on without it: "+strings.TrimSuffix(why, ".")+". It is tried "+
		"again in "+strs.Span(h.backoff)+".")
}

// Answers what the bridge asks of icebath's side of the managed calls of the host
type callbacks struct {
	host *Host
}
