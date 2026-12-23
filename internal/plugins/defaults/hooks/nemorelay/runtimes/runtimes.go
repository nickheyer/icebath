package runtimes

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Restart backoff limits: 1s minimum wait, exponential backoff up to 1m, reset after 10s healthy uptime.
const (
	firstWait   = time.Second
	longestWait = time.Minute
	healthyRun  = 10 * time.Second
)

// Failure history limit per host and graceful shutdown timeout.
const (
	keptFailures = 20
	shutdownWait = 15 * time.Second
)

// Monitoring event names emitted by runtimes.
const (
	HappeningExited   = "icebath.nemorelay.exited"
	HappeningRefused  = "icebath.nemorelay.refused"
	HappeningFallback = "icebath.nemorelay.fallback"
)

// Phase describes the lifecycle state of a profile's runtime.
type Phase string

const (
	// Disabled for the profile or not yet started.
	Stopped Phase = "stopped"
	// Provisioning the Python environment.
	Installing Phase = "installing"
	// Launching the interpreter and activating plugins.
	Starting Phase = "starting"
	Running  Phase = "running"
	// Exited unexpectedly and waiting for backoff restart.
	Waiting Phase = "waiting"
	// Cannot start until configuration or installation changes.
	Broken Phase = "broken"
)

// Failure records a runtime error timestamp and message for status sections and doctor checks.
type Failure struct {
	At   time.Time
	What string
}

// Counts tracks runtime activity since startup.
type Counts struct {
	Starts, Exits             int
	Tools, Models, Streams    int
	Refusals, Fallbacks, Lost int
}

// Runtimes manages one NeMo Relay host per profile, started lazily on demand.
type Runtimes struct {
	config   *config.Config
	packages *packages.Registry
	terminal *terminal.Registry
	mu       sync.Mutex
	hosts    map[string]*Host
	// Plugins file paths captured in StopProfile while profile config still exists, used by DeleteProfile.
	files map[string]string
	ended bool
	// Optional monitoring event callback.
	told func(event monitoring.Event)
	// Functions told when a profile's standing may have moved, with their own lock so they can be told while a host is locked.
	heard     sync.Mutex
	listeners map[int]func(profile string)
	listened  int
	// Lifetime of the background work hosts start (installs, starts, restarts after an exit or a settings change), ended by Close.
	ctx    context.Context
	cancel context.CancelFunc
}

func New(cfg *config.Config, pk *packages.Registry, tm *terminal.Registry) *Runtimes {
	ctx, cancel := context.WithCancel(context.Background())
	return &Runtimes{config: cfg, packages: pk, terminal: tm, hosts: map[string]*Host{}, files: map[string]string{},
		listeners: map[int]func(profile string){}, ctx: ctx, cancel: cancel}
}

// Context returns the lifetime of the background work the runtimes do, which ends when Close begins.
func (r *Runtimes) Context() context.Context {
	return r.ctx
}

// Listen calls fn with a profile whenever that profile's standing may have moved: its runtime changed phase, recorded a failure,
// counted a call, opened or closed a session scope, activated plugins or heard a plugin event, or the runtime's Python environment was
// installed, updated or removed, which fn hears with "" for every profile. It returns the function that stops the calls. fn runs on the
// goroutine making the change, possibly while a host is locked, so it must return at once and must not call into Runtimes.
func (r *Runtimes) Listen(fn func(profile string)) (stop func()) {
	r.heard.Lock()
	r.listened++
	id := r.listened
	r.listeners[id] = fn
	r.heard.Unlock()
	unheard := func() {}
	if r.packages != nil {
		if pm := r.packages.Host(); pm != nil {
			unheard = pm.ListenExtras(func(name string) {
				if name == nemorelayconfig.Extra {
					fn("")
				}
			})
		}
	}
	return func() {
		unheard()
		r.heard.Lock()
		delete(r.listeners, id)
		r.heard.Unlock()
	}
}

// moved tells every Listen function that profile's standing may have moved, or every profile's when profile is "".
func (r *Runtimes) moved(profile string) {
	r.heard.Lock()
	if len(r.listeners) == 0 {
		r.heard.Unlock()
		return
	}
	listeners := make([]func(profile string), 0, len(r.listeners))
	for _, fn := range r.listeners {
		listeners = append(listeners, fn)
	}
	r.heard.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// Telling registers a callback for runtime monitoring events.
func (r *Runtimes) Telling(tell func(event monitoring.Event)) {
	r.mu.Lock()
	r.told = tell
	r.mu.Unlock()
}

// On reports whether Relay is enabled for cfg and not bypassed by safe mode.
func On(cfg *config.Config) bool {
	return cfg != nil && cfg.GetBool(nemorelayconfig.Enabled) && !cfg.GetBool(launchconfig.SafeMode)
}

// over reports whether icebath is shutting down.
func (r *Runtimes) over() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ended
}

// Of returns the host for cfg's profile, or nil if Relay is disabled or shutting down.
func (r *Runtimes) Of(cfg *config.Config) *Host {
	if !On(cfg) {
		return nil
	}
	return r.Host(cfg.Profile())
}

// Host returns or creates the host for profile, or nil if shutting down.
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

// Hosts returns all created hosts sorted by profile name.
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

// settings returns the configuration scoped to profile.
func (r *Runtimes) settings(profile string) *config.Config {
	return r.config.In(profile)
}

// Python returns the runtime Python interpreter path if installed.
func (r *Runtimes) Python() (string, bool) {
	pm := r.packages.Host()
	if pm == nil {
		return "", false
	}
	return pm.ExtraPython(nemorelayconfig.Extra)
}

// StopProfile shuts down the runtime host for profile, removes its cached host entry, and records its plugins file path for cleanup.
func (r *Runtimes) StopProfile(profile string) error {
	file := PluginsFile(r.settings(profile))
	r.mu.Lock()
	h := r.hosts[profile]
	delete(r.hosts, profile)
	if file != "" {
		r.files[profile] = file
	}
	r.mu.Unlock()
	if h != nil {
		h.Stop(context.Background(), "profile stopped")
	}
	return nil
}

// DeleteProfile removes the filtered plugins copy for profile when the configured plugins file lies outside the profile folder.
func (r *Runtimes) DeleteProfile(profile string) error {
	r.mu.Lock()
	file := r.files[profile]
	delete(r.files, profile)
	r.mu.Unlock()
	if file == "" {
		file = PluginsFile(r.settings(profile))
	}
	if file == "" || fsx.Inside(file, r.config.ProfileDir(profile)) {
		return nil
	}
	if err := os.Remove(CopyOf(file, profile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// MoveProfile removes the old profile's filtered plugins copy beside the renamed profile's plugins file.
func (r *Runtimes) MoveProfile(old, renamed string) error {
	r.mu.Lock()
	delete(r.files, old)
	r.mu.Unlock()
	file := PluginsFile(r.settings(renamed))
	if file == "" {
		return nil
	}
	if err := os.Remove(CopyOf(file, old)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Close ends the background work and stops all profile runtimes concurrently during shutdown.
func (r *Runtimes) Close(ctx context.Context) {
	r.cancel()
	r.mu.Lock()
	r.ended = true
	hosts := make([]*Host, 0, len(r.hosts))
	for _, h := range r.hosts {
		hosts = append(hosts, h)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Go(func() { h.Stop(ctx, "icebath is shutting down") })
	}
	wg.Wait()
}

// Tend stops any running runtime when its profile has disabled Relay.
func (r *Runtimes) Tend(ctx context.Context) {
	for _, h := range r.Hosts() {
		if !On(h.settings()) && h.alive() != nil {
			h.Stop(ctx, "Relay was disabled for this profile")
		}
	}
}

// tell forwards an event to the monitoring callback if registered.
func (r *Runtimes) tell(event monitoring.Event) {
	r.mu.Lock()
	tell := r.told
	r.mu.Unlock()
	if tell != nil {
		tell(event)
	}
}

// Host manages the Relay runtime process, plugin state, and active sessions for one profile.
type Host struct {
	runtimes *Runtimes
	Profile  string

	mu sync.Mutex
	// Active bridge child process and monotonic start counter.
	child      *bridge.Child
	generation int
	phase      Phase
	why        string
	since      time.Time
	// Closed when an in-progress startup completes.
	starting chan struct{}
	// Restart backoff state and last start timestamp.
	backoff   time.Duration
	next      time.Time
	startedAt time.Time
	// Scheduled restart timer and stop counter to cancel stale startups.
	restart *time.Timer
	stops   int
	// Handshake info, plugin activation state, and plugins config fingerprint.
	hello     bridge.Hello
	activated bridge.Activated
	input     string
	// Tracked sessions, concurrent turns skipped, active flights, and counters.
	sessions map[string]*session
	skipped  map[string]bool
	flights  map[string]*flight
	failures []Failure
	counts   Counts
	// Keys of warnings already logged once.
	said map[string]bool
}

// Standing is a snapshot of a host's runtime status.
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
	// True if the plugins file or disabled plugin list changed since startup.
	Stale bool
}

// Standing returns a snapshot of the host's current state.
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

// Tail returns the last N lines of stderr from the running runtime.
func (h *Host) Tail(lines int) string {
	h.mu.Lock()
	child := h.child
	h.mu.Unlock()
	if child == nil {
		return ""
	}
	return child.Tail(lines)
}

// settings returns the configuration for this host's profile.
func (h *Host) settings() *config.Config {
	return h.runtimes.settings(h.Profile)
}

// moved tells the Runtimes listeners that this host's standing may have moved.
func (h *Host) moved() {
	h.runtimes.moved(h.Profile)
}

// fail records a redacted failure and logs a warning.
func (h *Host) fail(what string) {
	h.keep(what)
	log.Warn().Str("profile", h.Profile).Msg(what)
}

// keep stores a redacted failure message in the bounded failure list.
func (h *Host) keep(what string) {
	what = redact.LogLine(redact.Logged(what))
	h.mu.Lock()
	h.failures = append(h.failures, Failure{At: time.Now(), What: what})
	if len(h.failures) > keptFailures {
		h.failures = h.failures[len(h.failures)-keptFailures:]
	}
	h.mu.Unlock()
	h.moved()
}

// once logs a failure once per key and always records it in the failure list.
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

// ready returns a running bridge child, starting one if necessary and waiting up to wait.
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

// start provisions Python if missing, launches the bridge, verifies its version, and activates plugins.
func (h *Host) start(done chan struct{}) {
	defer func() {
		h.mu.Lock()
		h.starting = nil
		h.mu.Unlock()
		close(done)
	}()
	ctx := h.runtimes.ctx
	cfg := h.settings()
	h.mu.Lock()
	stops := h.stops
	h.mu.Unlock()
	h.phased(Starting, "")
	python, ok := h.runtimes.Python()
	if !ok {
		pm := h.runtimes.packages.Host()
		if pm == nil {
			h.broken("No package manager is available to install the NeMo Relay runtime.")
			return
		}
		if reason, known := pm.ExtraUnsupported(nemorelayconfig.Extra); known && reason != "" {
			h.broken("Cannot install NeMo Relay on this machine: " + reason)
			return
		}
		h.phased(Installing, "")
		installed, err := pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, nil)
		if err != nil {
			h.broken("Failed to install the NeMo Relay runtime: " + strings.TrimSuffix(err.Error(), ".") + ".")
			return
		}
		// One Python environment serves every profile, so each profile's standing moved.
		h.runtimes.moved("")
		python = installed
		h.phased(Starting, "")
	}
	child, err := h.launch(ctx, cfg, python)
	if stale, isStale := errors.AsType[*bridge.Stale](err); isStale {
		log.Info().Str("profile", h.Profile).Msgf("Rewriting NeMo Relay bridge at %s", stale.Path)
		child, err = h.launch(ctx, cfg, python)
	}
	if err != nil {
		h.ended(err.Error())
		return
	}
	if child.Hello.Relay != nemorelayconfig.Version {
		child.Close()
		h.broken(fmt.Sprintf("NeMo Relay %s is installed, but icebath requires %s. Reinstall it with /nemorelay reinstall.", child.Hello.Relay,
			nemorelayconfig.Version))
		return
	}
	h.mu.Lock()
	// Discard the child if the host stopped or shut down while starting.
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

// launch spawns the Python bridge process for the host.
func (h *Host) launch(ctx context.Context, cfg *config.Config, python string) (*bridge.Child, error) {
	tm := h.runtimes.terminal.Host()
	if tm == nil {
		return nil, errors.New("This server has no process host to start the NeMo Relay runtime with.")
	}
	runtime := make([]byte, 16)
	rand.Read(runtime)
	return bridge.Start(ctx, tm, bridge.Launch{Python: python, Dir: cfg.ProfileDir(h.Profile), Env: tm.ChildEnv(cfg, nil),
		Log: LogPath(cfg), Config: cfg}, &callbacks{host: h}, bridge.Initialize{Profile: h.Profile, Schema: bridge.SchemaVersion,
		Runtime: hex.EncodeToString(runtime)})
}

// activate filters disabled plugins from the plugins file, sends them to the runtime, and verifies none loaded.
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
	h.moved()
	switch activated.State {
	case bridge.Failed:
		h.fail("Failed to activate NeMo Relay plugins for this profile. Recording scopes only: " + activated.Failure)
	case bridge.Foreign:
		h.fail("Another NeMo Relay plugin host controls the configuration, so profile plugins were not activated: " +
			activated.Failure)
	case bridge.Refused:
		return Unused(activated, plugins.File)
	}
	return ""
}

// Unused formats an error explaining why a runtime that loaded disabled plugins cannot be used.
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
	return fmt.Sprintf("The NeMo Relay runtime loaded disabled plugins (%s) for this profile, so sessions will proceed without "+
		"Relay. Plugins files read: %s. Remove %s from the config file or enable them with /nemorelay run %s, then restart "+
		"with /nemorelay restart.", strs.And(names), from, strs.And(names), strings.Join(names, " "))
}

// Stale reports whether the plugins file or disabled plugin list changed since startup.
func (h *Host) Stale() bool {
	_, input := Plugins(h.settings())
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.child != nil && h.input != "" && input != h.input
}

// Plugins returns the profile's plugins config and a content-based fingerprint for staleness detection.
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

// LogPath returns the stderr log file path for the profile's runtime.
func LogPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", nemorelayconfig.LogName)
}

// watch waits for the child process to exit, updates backoff state, and schedules a restart.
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
	h.phased(Waiting, cmp.Or(said, "process exited"))
	h.fail("The NeMo Relay runtime exited, so sessions will proceed without it until it restarts: " + cmp.Or(said, "no output") + ".")
	h.runtimes.tell(monitoring.Event{Name: HappeningExited, Cause: monitoring.Classify(said), Labels: map[string]string{"profile": h.Profile}})
	if On(h.settings()) {
		h.mu.Lock()
		if h.child == nil && h.stops == stops {
			h.restart = time.AfterFunc(time.Until(next), func() { h.ready(h.runtimes.ctx, 0) })
		}
		h.mu.Unlock()
	}
}

// Stop gracefully shuts down sessions and plugins, closes the runtime, and sets the phase.
func (h *Host) Stop(ctx context.Context, why string) {
	h.mu.Lock()
	child := h.child
	h.child = nil
	starting := h.starting
	h.stops++
	if h.restart != nil {
		h.restart.Stop()
		h.restart = nil
	}
	h.mu.Unlock()
	if child != nil {
		bounded, cancel := context.WithTimeout(ctx, shutdownWait)
		if err := child.Call(bounded, bridge.MethodShutdown, map[string]any{}, nil); err != nil && child.Alive() {
			log.Warn().Str("profile", h.Profile).Err(err).Msg("NeMo Relay runtime failed to close sessions and plugins within shutdown timeout")
		}
		cancel()
		child.Close()
	}
	if starting != nil {
		select {
		case <-starting:
		case <-ctx.Done():
		case <-time.After(shutdownWait):
		}
	}
	h.phased(Stopped, why)
}

// Restart stops the runtime, clears backoff and broken state, and waits for a fresh start.
func (h *Host) Restart(ctx context.Context) error {
	h.Stop(ctx, "")
	h.mu.Lock()
	h.backoff, h.next = 0, time.Time{}
	h.phase, h.why = Stopped, ""
	h.said = map[string]bool{}
	h.mu.Unlock()
	if h.ready(ctx, h.settings().GetDuration(nemorelayconfig.PluginTimeout)) == nil {
		standing := h.Standing()
		return errors.New(cmp.Or(standing.Why, "The NeMo Relay runtime did not start within the timeout."))
	}
	return nil
}

// phased moves the host to phase for why, telling the listeners when either changed.
func (h *Host) phased(phase Phase, why string) {
	h.mu.Lock()
	moved := h.phase != phase || h.why != why
	if h.phase != phase {
		h.since = time.Now()
	}
	h.phase, h.why = phase, why
	h.mu.Unlock()
	if moved {
		h.moved()
	}
}

// broken marks the host broken until configuration or installation changes.
func (h *Host) broken(why string) {
	h.phased(Broken, why)
	h.once("broken:"+why, why)
}

// ended records a startup failure and schedules a backoff retry.
func (h *Host) ended(why string) {
	h.mu.Lock()
	h.backoff = min(max(firstWait, h.backoff*2), longestWait)
	h.next = time.Now().Add(h.backoff)
	h.mu.Unlock()
	h.phased(Waiting, why)
	h.once("start:"+why, "Failed to start the NeMo Relay runtime, so sessions will proceed without it: "+strings.TrimSuffix(why, ".")+". Retrying in "+
		strs.Span(h.backoff)+".")
}

// callbacks dispatches bridge requests for managed calls on the host.
type callbacks struct {
	host *Host
}
