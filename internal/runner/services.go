package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Exponential backoff bounds for restarting crashed services (1s initial, doubling up to 1m while runs last under 10s).
const (
	firstWait   = time.Second
	longestWait = time.Minute
	healthyRun  = 10 * time.Second
)

// serviceWatch is the fallback polling interval for service state, marks, and readiness when file watches are untrusted.
const serviceWatch = 2 * time.Second

// claimLook is how often a multi-instance runner checks for released schedule claims (handoff or crashed holder).
const claimLook = time.Minute

// awaitPoll is the polling interval while waiting for remote services in Await.
const awaitPoll = 250 * time.Millisecond

// Service control verbs.
const (
	VerbUp      = "up"
	VerbDown    = "down"
	VerbOnce    = "once"
	VerbRestart = "restart"
)

// Verbs lists supported service control verbs in display order.
var Verbs = []string{VerbUp, VerbDown, VerbOnce, VerbRestart}

// Service wait targets for Await.
const (
	UntilUp    = "up"
	UntilReady = "ready"
	UntilDown  = "down"
)

// Untils lists supported Await targets in display order.
var Untils = []string{UntilUp, UntilReady, UntilDown}

// Service run termination kinds.
const (
	EndStopped  = "stopped"
	EndReturned = "returned"
	EndFailed   = "failed"
	EndPanicked = "panicked"
	EndDown     = "down"
)

// End describes how a service's last run finished.
type End struct {
	At    time.Time     `json:"at"`
	Ran   time.Duration `json:"ran"`
	Kind  string        `json:"kind"`
	Cause string        `json:"cause"`
}

// Died reports whether the service run exited unexpectedly without being stopped or marked permanently down.
func (e End) Died() bool {
	return e.Kind == EndReturned || e.Kind == EndFailed || e.Kind == EndPanicked
}

// Standing is a snapshot of a supervised service's state in a local or remote icebath process.
type Standing struct {
	Service
	PID        int       `json:"pid"`
	Server     bool      `json:"server,omitempty"`
	Elsewhere  bool      `json:"-"`
	Wanted     bool      `json:"wanted"`
	Held       bool      `json:"held,omitempty"`
	Up         bool      `json:"up"`
	Since      time.Time `json:"since"`
	Stopping   bool      `json:"stopping,omitempty"`
	Late       bool      `json:"late,omitempty"`
	Ready      bool      `json:"ready,omitempty"`
	ReadySince time.Time `json:"ready_since,omitzero"`
	Unready    string    `json:"unready,omitempty"`
	Once       bool      `json:"once,omitempty"`
	Gone       string    `json:"gone,omitempty"`
	Starts     int       `json:"starts"`
	Deaths     int       `json:"deaths,omitempty"`
	Failing    int       `json:"failing,omitempty"`
	Last       End       `json:"last,omitzero"`
	Next       time.Time `json:"next,omitzero"`
	Profiles   []string  `json:"profiles,omitempty"`
}

// Unwell returns a user-facing description if the service is unhealthy (permanently down, crashing, restarting, or unready), or empty if
// healthy or intentionally stopped.
func (s Standing) Unwell() string {
	switch {
	case s.Gone != "":
		return "Stopped until restarted. " + s.Gone
	case !s.Wanted:
		return ""
	case s.Stopping:
		return "Restarting."
	case !s.Up && !s.Next.IsZero() && s.Last.Died():
		return "Crashed. Restarts at " + s.Next.Local().Format(time.TimeOnly) + ". " + s.Last.Cause
	case !s.Up:
		return "Stopped, starting soon."
	case !s.Ready:
		return cmp.Or(s.Unready, "Not ready yet.")
	}
	return ""
}

// Crashing is how many runs in a row that end within ten seconds make a service count as crash-looping.
const Crashing = 3

// Service health verdicts, as Health reports them.
const (
	HealthFailed  = "failed"
	HealthStopped = "stopped"
	HealthUnwell  = "unwell"
	HealthWell    = "well"
)

// Health classifies the service: failed when it stopped for good, keeps crashing (Crashing runs in a row) or went past its stop timeout,
// stopped when the user stopped it or nothing wants it running, unwell when Unwell says why it does not work as wanted, and well
// otherwise.
func (s Standing) Health() string {
	switch {
	case s.Gone != "" || s.Failing >= Crashing || s.Late:
		return HealthFailed
	case s.Held || !s.Wanted:
		return HealthStopped
	case s.Unwell() != "":
		return HealthUnwell
	}
	return HealthWell
}

// Verbs lists the control verbs that change the service as it stands: restart and down while it is wanted, up while it is not, and once
// unless it already runs once.
func (s Standing) Verbs() []string {
	out := []string{VerbUp}
	if s.Wanted {
		out = []string{VerbRestart, VerbDown}
	}
	if !s.Once {
		out = append(out, VerbOnce)
	}
	return out
}

// Said returns a short status phrase without a trailing period (for example, "Up for 3 hours, ready").
func (s Standing) Said() string {
	since := strs.Rounded(time.Since(s.Since))
	var said string
	switch {
	case s.Stopping && s.Late:
		said = "Stopping for " + since + " (exceeded timeout)"
	case s.Stopping && s.Wanted:
		said = "Restarting"
	case s.Stopping:
		said = "Stopping"
	case s.Up && s.Ready:
		said = "Up for " + since + ", ready"
	case s.Up:
		said = "Up for " + since + ", not ready"
	case s.Gone != "":
		said = "Stopped permanently"
	case s.Held:
		said = "Stopped by user"
	case !s.Wanted:
		said = "Stopped"
	case !s.Next.IsZero():
		said = "Stopped, restarting in " + strs.About(time.Until(s.Next))
	default:
		said = "Stopped, starting"
	}
	if s.Once && s.Up {
		said += ", no restart after exit"
	}
	return said
}

// supervisor manages all supervised Starters and cross-process service coordination for a Runner.
type supervisor struct {
	mu      sync.Mutex
	tended  []*tended
	wake    chan struct{}
	halting bool
	// self is this instance's id, minted the first time it takes its lock, claims work or records anything under its name.
	self    atomic.Pointer[string]
	since   time.Time
	held    func()
	dirty   bool
	quit    context.CancelFunc
	watched chan struct{}
	wound   sync.Once
	late    error
}

// own returns this instance's id, minting it on first use.
func (s *supervisor) own() string {
	if id := s.self.Load(); id != nil {
		return *id
	}
	minted := strs.Random(12)
	s.self.CompareAndSwap(nil, &minted)
	return *s.self.Load()
}

// known returns this instance's id, or empty while nothing has minted it, which means no lock, claim or record names this instance.
func (s *supervisor) known() string {
	if id := s.self.Load(); id != nil {
		return *id
	}
	return ""
}

// tended tracks the runtime state of a single supervised Starter.
type tended struct {
	starter                  Starter
	name                     string
	wanted, held, once       bool
	gone                     string
	up, stopping, late       bool
	why                      string
	since, began, readySince time.Time
	unready                  string
	starts, deaths, failing  int
	backoff                  time.Duration
	last                     End
	next                     time.Time
	timer                    *time.Timer
	cancel                   context.CancelCauseFunc
	done                     chan struct{}
}

// serviceName matches valid lowercase service identifiers.
var serviceName = lazyRegexp(`^[a-z][a-z0-9.-]*$`)

// supervise initializes and starts all registered Starters (unless stopped by a user marker) and launches the service watch loop.
func (r *Runner) supervise() {
	starters := r.starters()
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.halting {
		return
	}
	now := time.Now()
	s.since = now
	taken, named := map[string]bool{}, serviceName()
	for i, starter := range starters {
		name := starter.Service().Name
		if !named.MatchString(name) || taken[name] {
			log.Error().Str("service", name).Int("place", i+1).Msg("Service has an invalid or duplicate name, registering by position")
			name = "service-" + strconv.Itoa(i+1)
		}
		taken[name] = true
		t := &tended{starter: starter, name: name, since: now, held: r.marked(name)}
		t.wanted = !t.held
		s.tended = append(s.tended, t)
	}
	if err := r.present(); err != nil {
		log.Warn().Err(err).Msg("Failed to publish service state for other icebath processes")
	}
	for _, t := range s.tended {
		if t.wanted {
			r.launch(t)
			continue
		}
		log.Info().Str("service", t.name).Msg("Service remains stopped due to user stop marker")
	}
	r.changed()
	ctx, quit := context.WithCancel(context.Background())
	s.quit, s.watched = quit, make(chan struct{})
	go r.watchServices(ctx, s.watched)
}

// watchServices synchronizes service marks, remote control requests, profile/file watches, readiness probes, and published state.
func (r *Runner) watchServices(ctx context.Context, done chan struct{}) {
	defer close(done)
	r.mu.Lock()
	watch, dbWatch := r.notices, r.dbNotices
	r.mu.Unlock()
	var notices, dbNotices *fsx.Watch
	if watch != nil {
		notices = watch()
		defer notices.Close()
	}
	if dbWatch != nil {
		dbNotices = dbWatch()
		defer dbNotices.Close()
	}
	seen, trusted := "", true
	profiles, steady := "", true
	processes, live := "", true
	files, unsure := map[string]string{}, map[string]bool{}
	claimed, crowded := time.Now(), len(running.Keys(r.config.Dir())) > 1
	for {
		// Refresh watched directories and caller-registered file lists on every pass.
		watched, databases := r.watched(), r.watchedDatabases()
		if notices != nil {
			notices.Set(append([]string{r.servicesFolder(), filepath.Dir(r.config.ProfileDir(profile.Default)), running.Folder(r.config.Dir())},
				watched...)...)
		}
		if dbNotices != nil {
			dbNotices.Set(databases...)
		}
		if stamp, settled := fsx.Settled(r.servicesFolder()); stamp != seen || !trusted {
			seen, trusted = stamp, settled
			r.marks()
			r.answer()
		}
		// Refresh scheduled profile claims when the profiles directory changes.
		if stamp, settled := fsx.Settled(filepath.Dir(r.config.ProfileDir(profile.Default))); stamp != profiles || !steady {
			profiles, steady = stamp, settled
			r.Starting()
		}
		// Refresh claims and notify waiters when peer icebath processes start or exit.
		if stamp, settled := running.Settled(r.config.Dir()); stamp != processes || !live {
			processes, live = stamp, settled
			crowded = len(running.Keys(r.config.Dir())) > 1
			r.Starting()
			r.mu.Lock()
			r.shift()
			r.mu.Unlock()
		}
		// Wake Shifted when watched files change, re-checking unsettled timestamps so rapid consecutive writes are not missed.
		now, doubtful, doubts := map[string]string{}, map[string]bool{}, false
		for _, path := range slices.Concat(watched, databases) {
			stamp, settled := fsx.Settled(path)
			now[path], doubtful[path] = stamp, !settled
			doubts = doubts || !settled
			if was, known := files[path]; known && (was != stamp || unsure[path]) {
				r.mu.Lock()
				r.shift()
				r.mu.Unlock()
			}
		}
		files, unsure = now, doubtful
		// Poll periodically for released claims when multiple icebath processes are running.
		if time.Since(claimed) >= claimLook {
			claimed = time.Now()
			if crowded = len(running.Keys(r.config.Dir())) > 1; crowded {
				r.Starting()
			}
		}
		readying := r.readying()
		if readying {
			r.sample()
		}
		// Grab the wake channel before publishing so concurrent changes trigger an immediate republish.
		wake := r.serviceWake()
		r.publish()
		// Fall back to periodic polling until file watches are trusted, timestamps stabilize, readiness probes stop, and state is published.
		var wait time.Duration
		heard := notices != nil && notices.Trusted() &&
			(len(databases) == 0 || dbNotices != nil && dbNotices.Trusted() && fsx.NameWatchHearsWrites)
		if !heard || !trusted || !steady || !live || doubts || readying || r.unkept() {
			wait = serviceWatch
		}
		// Ensure multi-process claim checks still run at least every claimLook.
		if crowded {
			if left := max(time.Until(claimed.Add(claimLook)), 0); wait == 0 || left < wait {
				wait = left
			}
		}
		var timer *time.Timer
		var due <-chan time.Time
		if wait > 0 || crowded {
			timer = time.NewTimer(wait)
			due = timer.C
		}
		var changed, dbChanged <-chan struct{}
		if notices != nil {
			changed = notices.Changed()
		}
		if dbNotices != nil {
			dbChanged = dbNotices.Changed()
		}
		// Republish local service changes immediately without forcing a full directory poll unless a timer is required.
		for woke := false; !woke; {
			select {
			case <-ctx.Done():
				woke = true
			case <-changed:
				woke = true
			case <-dbChanged:
				woke = true
			case <-due:
				woke = true
			case <-wake:
				wake = r.serviceWake()
				r.publish()
				woke = due == nil && (r.readying() || r.unkept())
			}
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// readying reports whether any running Readier service needs periodic readiness polling.
func (r *Runner) readying() bool {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.tended, func(t *tended) bool {
		_, ok := t.starter.(Readier)
		return ok && t.up && !t.stopping
	})
}

// serviceWake returns the channel closed on the next service state change.
func (r *Runner) serviceWake() <-chan struct{} {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wake
}

// unkept reports whether the instance lock has not yet been acquired for publishing service state.
func (r *Runner) unkept() bool {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held == nil && !s.halting
}

// changed marks published service state dirty and wakes watchers. Caller must hold s.mu.
func (r *Runner) changed() {
	s := &r.services
	s.dirty = true
	close(s.wake)
	s.wake = make(chan struct{})
}

// reclaimed publishes the service state again and wakes waiters after this process took or released a profile's schedule claim, because
// every service that works on claimed profiles lists them. Caller must hold r.mu and must not hold s.mu.
func (r *Runner) reclaimed() {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	r.changed()
}

// launch starts service t, deferring if less than firstWait has elapsed since its previous start. Caller must hold s.mu.
func (r *Runner) launch(t *tended) {
	if t.up || !t.wanted || t.gone != "" || r.services.halting {
		return
	}
	now := time.Now()
	if at := t.began.Add(firstWait); !t.began.IsZero() && now.Before(at) {
		r.schedule(t, at)
		return
	}
	r.unschedule(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	t.up, t.stopping, t.late, t.why = true, false, false, ""
	t.since, t.began, t.readySince, t.unready = now, now, time.Time{}, ""
	// Services without Readier are ready immediately on start.
	if _, ok := t.starter.(Readier); !ok {
		t.readySince = now
	}
	t.cancel, t.done = cancel, done
	t.starts++
	r.changed()
	log.Info().Str("service", t.name).Int("start", t.starts).Msg("Service started")
	go r.serve(t, ctx, done)
}

// serve runs t.starter.Start and records the outcome when it exits.
func (r *Runner) serve(t *tended, ctx context.Context, done chan struct{}) {
	defer close(done)
	panicked, err := r.call(t, ctx)
	r.returned(t, panicked, err)
}

// call invokes t.starter.Start and recovers any panic as an error.
func (r *Runner) call(t *tended, ctx context.Context) (panicked bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("service", t.name).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).
				Msg("Service panicked")
			panicked, err = true, fmt.Errorf("%v", p)
		}
	}()
	return false, t.starter.Start(ctx, r)
}

// returned records how a service run exited and schedules a restart if wanted.
func (r *Runner) returned(t *tended, panicked bool, err error) {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ran := now.Sub(t.began)
	t.cancel(nil)
	t.up, t.cancel, t.since, t.readySince, t.unready = false, nil, now, time.Time{}, ""
	end := End{At: now, Ran: ran}
	switch {
	case t.stopping:
		end.Kind, end.Cause = EndStopped, cmp.Or(t.why, "Stop requested.")
	case panicked:
		end.Kind, end.Cause = EndPanicked, "Panicked: "+strs.Sentence(cmp.Or(strs.Line(err.Error()), "no message"))
	case isDown(err):
		end.Kind, end.Cause = EndDown, strs.Full(strs.Line(err.Error()))
		t.gone, t.wanted = end.Cause, false
	case err != nil:
		end.Kind, end.Cause = EndFailed, strs.Full(strs.Line(err.Error()))
	default:
		end.Kind, end.Cause = EndReturned, "Exited unexpectedly without a stop request."
	}
	t.stopping, t.late, t.why, t.last = false, false, "", end
	if end.Died() {
		t.deaths++
		t.failing++
		if ran >= healthyRun {
			t.failing = 0
		}
	}
	if t.once {
		t.wanted, t.once = false, false
	}
	switch {
	case s.halting || !t.wanted:
	case end.Died():
		r.schedule(t, now.Add(r.delay(t, ran)))
	default:
		r.launch(t)
	}
	r.changed()
	event := log.Info()
	switch {
	case end.Kind == EndDown:
		event = log.Warn()
	case end.Died():
		event = log.Warn().Int("failing", t.failing)
		if !t.next.IsZero() {
			event = event.Str("next", strs.Span(time.Until(t.next).Round(time.Second)))
		}
	}
	event.Str("service", t.name).Str("kind", end.Kind).Str("ran", strs.Rounded(ran)).Str("cause", end.Cause).Msg("Service ended")
}

// delay computes the backoff before restarting a crashed service, resetting backoff after runs lasting at least healthyRun. Caller must
// hold s.mu.
func (r *Runner) delay(t *tended, ran time.Duration) time.Duration {
	if ran >= healthyRun {
		t.backoff = 0
		return max(0, firstWait-ran)
	}
	t.backoff = min(max(firstWait, t.backoff*2), longestWait)
	return t.backoff
}

// schedule sets a timer to launch t at the given time. Caller must hold s.mu.
func (r *Runner) schedule(t *tended, at time.Time) {
	r.unschedule(t)
	t.next = at
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(at), func() {
		s := &r.services
		s.mu.Lock()
		defer s.mu.Unlock()
		if t.timer != timer {
			return
		}
		t.timer, t.next = nil, time.Time{}
		r.launch(t)
		r.changed()
	})
	t.timer = timer
	r.changed()
}

// unschedule cancels any pending restart timer for t. Caller must hold s.mu.
func (r *Runner) unschedule(t *tended) {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.next = time.Time{}
}

// limit returns the shutdown timeout for service t.
func (r *Runner) limit(t *tended) time.Duration {
	return max(cmp.Or(t.starter.Service().Limit, r.config.GetDuration(runnerconfig.ServiceStop)), time.Second)
}

// ErrShutdown is passed as the context cancellation cause when icebath stops a service on shutdown.
var ErrShutdown = errors.New("icebath stopped.")

// quit requests t to stop with cause why and logs if it exceeds its shutdown timeout. Caller must hold s.mu.
func (r *Runner) quit(t *tended, why error) {
	r.unschedule(t)
	if !t.up || t.stopping {
		return
	}
	t.stopping, t.why = true, why.Error()
	t.cancel(why)
	r.changed()
	limit, done := r.limit(t), t.done
	time.AfterFunc(limit, func() {
		s := &r.services
		s.mu.Lock()
		late := t.done == done && t.up && t.stopping
		if late {
			t.late = true
			r.changed()
		}
		s.mu.Unlock()
		if late {
			log.Warn().Str("service", t.name).Str("limit", strs.Span(limit)).Msg("Service exceeded shutdown timeout")
		}
	})
}

// find returns the tended entry matching name, or nil if not found. Caller must hold s.mu.
func (r *Runner) find(name string) *tended {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, t := range r.services.tended {
		if t.name == name {
			return t
		}
	}
	return nil
}

// Carries reports whether service name owns runs from source (used to prevent a chat command from stopping its own transport).
func (r *Runner) Carries(name, source string) bool {
	s := &r.services
	s.mu.Lock()
	t := r.find(name)
	s.mu.Unlock()
	if t == nil {
		return false
	}
	registrant, ok := t.starter.(Registrant)
	if !ok {
		return false
	}
	return slices.ContainsFunc(registrant.Sources(), func(given Source) bool { return strings.EqualFold(given.Name, source) })
}

// unknownService formats an error listing valid service names when name is not found.
func unknownService(name string, standings []Standing) error {
	names := make([]string, 0, len(standings))
	for _, standing := range standings {
		if !slices.Contains(names, standing.Name) {
			names = append(names, standing.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("Unknown service %q: no services are running there.", name)
	}
	return fmt.Errorf("Unknown service %q. Available services: %s.", name, strs.And(names))
}

// Control applies verb (up, down, once, or restart) to service name, targeting pid if specified for another icebath process.
func (r *Runner) Control(name, verb string, pid int) (string, error) {
	verb = strings.ToLower(strings.TrimSpace(verb))
	if !slices.Contains(Verbs, verb) {
		return "", fmt.Errorf("Valid service actions are %s, not %q.", strs.Or(Verbs), verb)
	}
	if pid != 0 && pid != os.Getpid() && verb != VerbDown {
		return r.askOf(pid, name, verb)
	}
	s := &r.services
	s.mu.Lock()
	t := r.find(name)
	if t == nil {
		s.mu.Unlock()
		if verb == VerbUp || verb == VerbDown {
			// Allow global up/down markers even when the service only runs in another local process.
			for _, other := range r.others() {
				if other.Name == strings.ToLower(strings.TrimSpace(name)) {
					return r.markOther(other, verb)
				}
			}
		}
		return "", unknownService(name, r.Services())
	}
	defer s.mu.Unlock()
	title := t.starter.Service().Title
	switch verb {
	case VerbUp:
		if err := r.unmark(t.name); err != nil {
			return "", fmt.Errorf("Failed to start %s across all icebath processes: %v.", title, err)
		}
		t.held = false
		t.wanted, t.once, t.gone, t.backoff, t.failing = true, false, "", 0, 0
		r.changed()
		if t.up {
			if t.stopping {
				return title + " will restart once stopped.", nil
			}
			return title + " is running.", nil
		}
		r.launch(t)
		return title + " is starting.", nil
	case VerbDown:
		if err := r.mark(t.name); err != nil {
			return "", fmt.Errorf("Failed to stop %s across all icebath processes: %v.", title, err)
		}
		t.held = true
		t.wanted, t.once = false, false
		r.quit(t, errors.New("Stopped by user."))
		r.changed()
		return title + " is stopping and will stay stopped across all icebath processes until started.", nil
	case VerbOnce:
		t.wanted, t.once, t.gone = true, true, ""
		r.changed()
		if t.up {
			return title + " will continue running once and will not restart on exit.", nil
		}
		r.launch(t)
		return title + " is starting for a single run and will not restart on exit.", nil
	}
	if !t.wanted {
		return "", fmt.Errorf("%s is stopped and cannot be restarted. Start it with up instead.", title)
	}
	t.once, t.backoff, t.failing = false, 0, 0
	r.changed()
	if t.up {
		r.quit(t, errors.New("Restarted by user."))
		return title + " is stopping and will restart once stopped.", nil
	}
	r.unschedule(t)
	r.launch(t)
	return title + " is starting.", nil
}

// markOther updates the shared stop marker for a service that runs only in other local icebath processes.
func (r *Runner) markOther(other Standing, verb string) (string, error) {
	if verb == VerbUp {
		if err := r.unmark(other.Name); err != nil {
			return "", fmt.Errorf("Failed to start %s across all icebath processes: %v.", other.Title, err)
		}
		return other.Title + " will start in all icebath processes within a few seconds.", nil
	}
	if err := r.mark(other.Name); err != nil {
		return "", fmt.Errorf("Failed to stop %s across all icebath processes: %v.", other.Title, err)
	}
	return other.Title + " will stop in all icebath processes within a few seconds and remain stopped until started.", nil
}

// marks synchronizes local services with shared stop markers created or removed by other icebath processes.
func (r *Runner) marks() {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.halting {
		return
	}
	for _, t := range s.tended {
		marked := r.marked(t.name)
		if marked == t.held {
			continue
		}
		t.held = marked
		r.changed()
		if marked {
			t.wanted, t.once = false, false
			r.quit(t, errors.New("Stopped by user in another icebath process."))
			log.Info().Str("service", t.name).Msg("Service stopped from another icebath process")
			continue
		}
		t.wanted, t.once, t.gone, t.backoff, t.failing = true, false, "", 0, 0
		log.Info().Str("service", t.name).Msg("Service started from another icebath process")
		r.launch(t)
	}
}

// sample polls Readier services outside s.mu and updates their readiness timestamps and reasons.
func (r *Runner) sample() {
	type asking struct {
		t       *tended
		readier Readier
		began   time.Time
		why     string
	}
	s := &r.services
	s.mu.Lock()
	var asked []asking
	for _, t := range s.tended {
		if readier, ok := t.starter.(Readier); ok && t.up && !t.stopping {
			asked = append(asked, asking{t: t, readier: readier, began: t.began})
		}
	}
	s.mu.Unlock()
	for i := range asked {
		asked[i].why = unready(asked[i].readier)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, a := range asked {
		t := a.t
		if !t.up || t.stopping || !t.began.Equal(a.began) {
			continue
		}
		switch {
		case a.why == "" && t.readySince.IsZero():
			t.readySince, t.unready = now, ""
			r.changed()
			log.Info().Str("service", t.name).Msg("Service ready")
		case a.why != "" && (!t.readySince.IsZero() || t.unready != a.why):
			if !t.readySince.IsZero() {
				log.Warn().Str("service", t.name).Str("why", a.why).Msg("Service no longer ready")
			}
			t.readySince, t.unready = time.Time{}, a.why
			r.changed()
		}
	}
}

// unready invokes readier.Unready and converts any panic into a readiness failure message.
func unready(readier Readier) (why string) {
	defer func() {
		if p := recover(); p != nil {
			why = "Readiness check panicked: " + strs.Full(fmt.Sprint(p))
		}
	}()
	return strs.Full(strs.Line(readier.Unready()))
}

// standing builds a Standing snapshot for t. A service that works on claimed profiles lists the profiles this process claims whether it
// runs or not, so a caller that reaches one of them sees the service while it is stopped, restarting or crashed. Caller must hold s.mu.
func (r *Runner) standing(t *tended, serving bool, claimed []string) Standing {
	out := Standing{Service: t.starter.Service(), PID: os.Getpid(), Server: serving, Wanted: t.wanted, Held: t.held, Up: t.up, Since: t.since,
		Stopping: t.stopping, Late: t.late, Ready: t.up && !t.stopping && !t.readySince.IsZero(), Once: t.once, Gone: t.gone,
		Starts: t.starts, Deaths: t.deaths, Failing: t.failing, Last: t.last, Next: t.next}
	out.Name = t.name
	if out.Ready {
		out.ReadySince = t.readySince
	} else if t.up && !t.stopping {
		out.Unready = t.unready
	}
	if out.Claims {
		out.Profiles = claimed
	}
	return out
}

// here returns Standing snapshots for all local services without re-polling readiness.
func (r *Runner) here() []Standing {
	out, _, _ := r.tending()
	return out
}

// tending returns Standing snapshots for all local services without re-polling readiness, whether the services were registered (or
// shutdown began before they could be), and the channel closed on the next service state change, all read at one moment.
func (r *Runner) tending() ([]Standing, bool, <-chan struct{}) {
	r.mu.Lock()
	serving := r.serving
	claimed := make([]string, 0, len(r.claims))
	for profile := range r.claims {
		claimed = append(claimed, profile)
	}
	r.mu.Unlock()
	slices.Sort(claimed)
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Standing, 0, len(s.tended))
	for _, t := range s.tended {
		out = append(out, r.standing(t, serving, claimed))
	}
	return out, !s.since.IsZero() || s.halting, s.wake
}

// Here samples readiness and returns Standing snapshots for all services in this process.
func (r *Runner) Here() []Standing {
	r.sample()
	return r.here()
}

// Services returns Standing snapshots for this process's services followed by snapshots for all other local icebath processes.
func (r *Runner) Services() []Standing {
	return append(r.Here(), r.others()...)
}

// HostOnly rejects service control commands sent over a profile-scoped ticket because services are host-wide.
const HostOnly = "This connection's ticket is scoped to a single profile and cannot control host services."

// Visible filters standings to services claiming at least one profile accepted by reaches,
// trimming each standing's Profiles slice to the visible profiles.
func Visible(standings []Standing, reaches func(profile string) bool) []Standing {
	out := make([]Standing, 0, len(standings))
	for _, standing := range standings {
		var profiles []string
		for _, profile := range standing.Profiles {
			if profile != "" && reaches(profile) {
				profiles = append(profiles, profile)
			}
		}
		if len(profiles) == 0 {
			continue
		}
		standing.Profiles = profiles
		out = append(out, standing)
	}
	return out
}

// Exited is returned when waiting for another icebath process's services to become up or ready and that process exits before the target
// state is reached.
type Exited struct {
	PID   int
	Until string
}

func (e *Exited) Error() string {
	return fmt.Sprintf("Icebath process %d exited during the wait, so its services cannot become %s. Start icebath again, "+
		"then wait on the new process.", e.PID, e.Until)
}

// Await waits until the named services (or all services if names is empty) reach state until (all or any), or ctx cancels.
func (r *Runner) Await(ctx context.Context, names []string, until string, any bool, pid int) ([]Standing, bool, error) {
	return r.AwaitVisible(ctx, names, until, any, pid, nil)
}

// AwaitVisible behaves like Await while filtering each snapshot through visible. Hidden claim-scoped services count as down rather than
// unknown (both when named explicitly and when waiting on all services while none are visible). Waiting defers until local services finish
// registering, and services in another process count as down if that process exits.
func (r *Runner) AwaitVisible(ctx context.Context, names []string, until string, any bool, pid int,
	visible func([]Standing) []Standing) ([]Standing, bool, error) {
	until = strings.ToLower(strings.TrimSpace(until))
	if !slices.Contains(Untils, until) {
		return nil, false, fmt.Errorf("Valid wait targets are %s, not %q.", strs.Or(Untils), until)
	}
	wanted := make([]string, 0, len(names))
	for _, name := range names {
		wanted = append(wanted, strings.ToLower(strings.TrimSpace(name)))
	}
	elsewhere := pid != 0 && pid != os.Getpid()
	// Track service names seen in earlier snapshots along with the peer process's published instance ID.
	known, id := map[string]bool{}, ""
	var all, picked []Standing
	for {
		// Another process is polled for its published page, while local services wake the wait through the channel tending returns.
		var wake <-chan struct{}
		registered := true
		if elsewhere {
			page, found, ok := r.pageOf(pid)
			switch {
			case ok:
				all, id = page.standings(), found
			case id == "":
				return nil, false, fmt.Errorf("No running icebath process with PID %d has active services on this machine.", pid)
			case r.ownerGone(id):
				if until != UntilDown {
					return nil, false, &Exited{PID: pid, Until: until}
				}
				all = nil
			}
			// A page that could not be read while its process still holds the instance lock leaves the last snapshot standing.
		} else {
			r.sample()
			all, registered, wake = r.tending()
		}
		if registered {
			var (
				met bool
				err error
			)
			if picked, met, err = weigh(all, wanted, known, until, any, visible); err != nil || met {
				return picked, met, err
			}
		}
		select {
		case <-ctx.Done():
			return picked, false, nil
		case <-wake:
		case <-time.After(awaitPoll):
		}
	}
}

// weigh selects target services from a snapshot and evaluates whether all (or any) reached until.
// known accumulates already-seen lowercase service names so a service disappearing mid-wait
// counts as down rather than unknown.
func weigh(all []Standing, names []string, known map[string]bool, until string, any bool,
	visible func([]Standing) []Standing) ([]Standing, bool, error) {
	seen := all
	if visible != nil {
		seen = visible(slices.Clone(all))
	}
	picked, away := seen, 0
	switch {
	case len(names) > 0:
		picked = nil
		for _, name := range names {
			named := func(s Standing) bool { return s.Name == name }
			if i := slices.IndexFunc(seen, named); i >= 0 {
				picked = append(picked, seen[i])
				continue
			}
			if i := slices.IndexFunc(all, named); i >= 0 && !all[i].Claims || i < 0 && !known[name] {
				return nil, false, unknownService(name, seen)
			}
			away++
		}
	case len(seen) == 0:
		for _, standing := range all {
			if standing.Claims {
				away++
			}
		}
	}
	for _, standing := range all {
		known[standing.Name] = true
	}
	reached := 0
	if until == UntilDown {
		reached = away
	}
	for _, standing := range picked {
		if standing.reached(until) {
			reached++
		}
	}
	return picked, reached == len(picked)+away || any && reached > 0, nil
}

// reached reports whether s satisfies the wait target until.
func (s Standing) reached(until string) bool {
	switch until {
	case UntilUp:
		return s.Up && !s.Stopping
	case UntilReady:
		return s.Up && s.Ready
	}
	return !s.Up
}

// halting marks shutdown onset, stops the watch loop, and splits services into early-stop and Last groups in reverse registration order.
func (r *Runner) halting() (first, last []*tended) {
	s := &r.services
	s.mu.Lock()
	s.halting = true
	quit, watched := s.quit, s.watched
	for _, t := range slices.Backward(s.tended) {
		r.unschedule(t)
		if t.starter.Service().Last {
			last = append(last, t)
			continue
		}
		first = append(first, t)
	}
	r.changed()
	s.mu.Unlock()
	if quit != nil {
		quit()
		<-watched
	}
	return first, last
}

// stopEach stops all running services in group concurrently and returns errors for any that exceed their shutdown timeout.
func (r *Runner) stopEach(group []*tended) []error {
	type waiting struct {
		title string
		limit time.Duration
		until time.Time
		done  chan struct{}
	}
	s := &r.services
	s.mu.Lock()
	var waits []waiting
	for _, t := range group {
		if !t.up {
			continue
		}
		limit := r.limit(t)
		r.quit(t, ErrShutdown)
		waits = append(waits, waiting{title: t.starter.Service().Title, limit: limit, until: time.Now().Add(limit), done: t.done})
	}
	s.mu.Unlock()
	var late []error
	for _, w := range waits {
		select {
		case <-w.done:
		case <-time.After(time.Until(w.until)):
			late = append(late, fmt.Errorf("%s did not stop within %s.", w.title, strs.Span(w.limit)))
		}
	}
	return late
}
