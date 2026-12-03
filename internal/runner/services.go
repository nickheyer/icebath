package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The ladder of starts after a service died: never sooner than a second after its last start, each wait twice the one before while its
// runs keep ending before they lasted ten seconds, never more than a minute
const (
	firstWait   = time.Second
	longestWait = time.Minute
	healthyRun  = 10 * time.Second
)

// How often the watch looks at the folder of the marks of services taken down and of the asks of other icebaths, and at whether each
// service up is ready
const serviceWatch = 2 * time.Second

// claimLook is how often the watch looks for a claim another icebath released, while more than one icebath runs.
// A server gives a claim up to a window that asks, and a crashed holder frees one, and neither changes a folder.
const claimLook = time.Minute

// How often a wait for services looks again at whether each is ready, and at the services of another icebath
const awaitPoll = 250 * time.Millisecond

// What a person asks of a service
const (
	// Wanted up from now on and started at once, whatever kept it down
	VerbUp = "up"
	// Taken down, which every icebath of this computer keeps until a person brings it up
	VerbDown = "down"
	// Started for one run, or let run on, and not started again once that run ends
	VerbOnce = "once"
	// Stopped and started again at once, wanted up from then on
	VerbRestart = "restart"
)

// What a person may ask of a service, in the order the words are offered
var Verbs = []string{VerbUp, VerbDown, VerbOnce, VerbRestart}

// What a wait for services waits for
const (
	// A run of it goes on and was not asked to stop
	UntilUp = "up"
	// It is up and does what it is for
	UntilReady = "ready"
	// Its run ended, and no run of it goes on
	UntilDown = "down"
)

// What a wait may wait for, in the order the words are offered
var Untils = []string{UntilUp, UntilReady, UntilDown}

// How a run of a service ended
const (
	// A person or icebath asked it to stop
	EndStopped = "stopped"
	// It returned before it was asked to stop
	EndReturned = "returned"
	// It returned an error
	EndFailed = "failed"
	// It failed with a fault, a panic of the code
	EndPanicked = "panicked"
	// It said it must stay down until a person brings it up
	EndDown = "down"
)

// How a run of a service ended
type End struct {
	At time.Time `json:"at"`
	// How long it ran
	Ran time.Duration `json:"ran"`
	// One of the End kinds
	Kind string `json:"kind"`
	// Why it ended, a sentence
	Cause string `json:"cause"`
}

// The run died: it ended without being asked to, and was not one that must stay down
func (e End) Died() bool {
	return e.Kind == EndReturned || e.Kind == EndFailed || e.Kind == EndPanicked
}

// How a service stands in an icebath of this computer
type Standing struct {
	Service
	// Icebath it runs in: its process, whether that is icebath server, and whether it is another icebath than this one
	PID       int  `json:"pid"`
	Server    bool `json:"server,omitempty"`
	Elsewhere bool `json:"-"`
	// It is wanted up, and a person took it down, which every icebath of this computer keeps until they bring it up
	Wanted bool `json:"wanted"`
	Held   bool `json:"held,omitempty"`
	// A run of it goes on, its Start not returned yet, and since when it is up or down
	Up    bool      `json:"up"`
	Since time.Time `json:"since"`
	// It was asked to stop and its run has not ended yet, and it went past the time it may take to stop
	Stopping bool `json:"stopping,omitempty"`
	Late     bool `json:"late,omitempty"`
	// It does what it is for, since when, or why not
	Ready      bool      `json:"ready,omitempty"`
	ReadySince time.Time `json:"ready_since,omitzero"`
	Unready    string    `json:"unready,omitempty"`
	// It is not started again once its run ends
	Once bool `json:"once,omitempty"`
	// Why it stays down until a person brings it up, as it said; empty when it does not
	Gone string `json:"gone,omitempty"`
	// Runs started in that icebath, those that died, and how many in a row died before they lasted ten seconds
	Starts  int `json:"starts"`
	Deaths  int `json:"deaths,omitempty"`
	Failing int `json:"failing,omitempty"`
	// How its last run ended, zero before one did
	Last End `json:"last,omitzero"`
	// When it is started next, zero for no start to come
	Next time.Time `json:"next,omitzero"`
	// Profiles whose schedules it works on there, for a service that works on those alone
	Profiles []string `json:"profiles,omitempty"`
}

// Why the service is not well, a sentence a person reads; empty when it is: up and ready, or down because a person took it down or ran
// it once. A service that says it must stay down is not well until a person brings it up
func (s Standing) Unwell() string {
	switch {
	case s.Gone != "":
		return "It stays down. " + s.Gone
	case !s.Wanted:
		return ""
	case s.Stopping:
		return "It is stopping to start again."
	case !s.Up && !s.Next.IsZero() && s.Last.Died():
		return "It died and starts again at " + s.Next.Local().Format(time.TimeOnly) + ". " + s.Last.Cause
	case !s.Up:
		return "It is down and about to start."
	case !s.Ready:
		return cmp.Or(s.Unready, "It is not ready yet.")
	}
	return ""
}

// How the service stands, in words a person reads with no trailing period, such as "Up for 3 hours, ready" or "Down, started again in 8
// seconds"
func (s Standing) Said() string {
	since := strs.Rounded(time.Since(s.Since))
	var said string
	switch {
	case s.Stopping && s.Late:
		said = "Stopping for " + since + ", longer than it may take"
	case s.Stopping && s.Wanted:
		said = "Stopping to start again"
	case s.Stopping:
		said = "Stopping"
	case s.Up && s.Ready:
		said = "Up for " + since + ", ready"
	case s.Up:
		said = "Up for " + since + ", not ready"
	case s.Gone != "":
		said = "Down for good"
	case s.Held:
		said = "Down, taken down by a person"
	case !s.Wanted:
		said = "Down"
	case !s.Next.IsZero():
		said = "Down, started again in " + strs.About(time.Until(s.Next))
	default:
		said = "Down, starting"
	}
	if s.Once && s.Up {
		said += ", not started again once this run ends"
	}
	return said
}

// The Starters of this icebath as the runner keeps them going
type supervisor struct {
	mu sync.Mutex
	// Every service, in the order its Starter was registered
	tended []*tended
	// Closed and made again at every change of a service, which waits wake on
	wake chan struct{}
	// This icebath stops, so nothing starts any more
	halting bool
	// Id of this icebath among those that keep the state of their services in the settings folder, when it began keeping them, the lock it
	// holds on it while it runs, and whether what is kept there is behind
	id    string
	since time.Time
	held  func()
	dirty bool
	// Ends the watch, and closed once it returned
	quit    context.CancelFunc
	watched chan struct{}
	// The stop as icebath stops, once, and the services that did not stop within their time
	wound sync.Once
	late  error
}

// One service as the runner keeps it going
type tended struct {
	starter Starter
	// Name it is kept under, its own unless that was no name or taken
	name string
	// Wanted up; a person took it down, as the mark in the settings folder said at the last look; not started again once its run ends;
	// why it stays down, as it said
	wanted, held, once bool
	gone               string
	// A run goes on, and was asked to stop: why, and whether it went past its time
	up, stopping, late bool
	why                string
	// Since when it is up or down, when its run going on or its last run started, and since when the run is ready, or why not
	since, began, readySince time.Time
	unready                  string
	starts, deaths, failing  int
	// Wait before the start after the last death, doubled while runs die young
	backoff time.Duration
	last    End
	// The next start and the timer of it
	next  time.Time
	timer *time.Timer
	// Ends the run going on with why, and closed once its Start returned
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// Names a service may have: lower case letters, digits, dots and dashes, a letter first
var serviceName = regexp.MustCompile(`^[a-z][a-z0-9.-]*$`)

// Starts keeping the services of the Starters going: each up unless a person took it down, and the watch every while after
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
	taken := map[string]bool{}
	for i, starter := range starters {
		name := starter.Service().Name
		if !serviceName.MatchString(name) || taken[name] {
			log.Error().Str("service", name).Int("place", i+1).Msg("A service has no name of its own, so it is kept under its place")
			name = "service-" + strconv.Itoa(i+1)
		}
		taken[name] = true
		t := &tended{starter: starter, name: name, since: now, held: r.marked(name)}
		t.wanted = !t.held
		s.tended = append(s.tended, t)
	}
	if err := r.present(); err != nil {
		log.Warn().Err(err).Msg("The state of the services could not be kept for the other icebaths of this computer")
	}
	for _, t := range s.tended {
		if t.wanted {
			r.launch(t)
			continue
		}
		log.Info().Str("service", t.name).Msg("A service stays down, as a person took it down")
	}
	r.changed()
	ctx, quit := context.WithCancel(context.Background())
	s.quit, s.watched = quit, make(chan struct{})
	go r.watchServices(ctx, s.watched)
}

// Keeps the services in step with other icebaths. It reads the marks and asks in the services folder once that folder changed, and again
// while its stamp is too recent to tell a further change (fsx.Settled). It asks each service that reports readiness whether it is ready,
// and keeps the state of the services for the other icebaths once it changed. It looks when the file watches report a change or a
// service changes, and every serviceWatch while no trusted watch hears every change
func (r *Runner) watchServices(ctx context.Context, done chan struct{}) {
	defer close(done)
	r.mu.Lock()
	notices, dbNotices := r.notices, r.dbNotices
	r.mu.Unlock()
	seen, trusted := "", true
	profiles, steady := "", true
	processes, live := "", true
	files, unsure := map[string]string{}, map[string]bool{}
	claimed, crowded := time.Now(), len(running.Keys(r.config.Dir())) > 1
	for {
		// Each look watches the three folders and the current files the sleepers read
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
		// A profile made, renamed or removed changes this folder, and Starting then tells Shifted
		if stamp, settled := fsx.Settled(filepath.Dir(r.config.ProfileDir(profile.Default))); stamp != profiles || !steady {
			profiles, steady = stamp, settled
			r.Starting()
		}
		// Another icebath that starts or ends changes this folder: Starting takes a claim it released, and sleepers look again
		if stamp, settled := running.Settled(r.config.Dir()); stamp != processes || !live {
			processes, live = stamp, settled
			crowded = len(running.Keys(r.config.Dir())) > 1
			r.Starting()
			r.mu.Lock()
			r.shift()
			r.mu.Unlock()
		}
		// A watched file another icebath wrote wakes the sleepers that read it. A stamp taken too soon after a write can miss the next one,
		// so such a file wakes them at every look until its stamp settles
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
		// A crashed icebath's record stays while the system frees its claim, so only a look moves that claim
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
		// The wake is taken before publish, so a change after publish closes it and is kept at once
		wake := r.serviceWake()
		r.publish()
		// A missed wake leaves a service stopped in another window running, a released claim untaken and a sleeper past its job, so the
		// period stays until the watch is trusted. It also stays while a stamp changed too lately to tell the next change, while a service
		// reports whether it is ready, and while this icebath's place is not kept yet. A name watch misses a database written in place on
		// the systems with kqueue
		var wait time.Duration
		heard := notices != nil && notices.Trusted() &&
			(len(databases) == 0 || dbNotices != nil && dbNotices.Trusted() && fsx.NameWatchHearsWrites)
		if !heard || !trusted || !steady || !live || doubts || readying || r.unkept() {
			wait = serviceWatch
		}
		// While another icebath runs, the look for a released claim comes every claimLook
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
		// When a service in this icebath changes, publish keeps the change for the others at once. A whole look follows only when the
		// period must start, as for a service that reports readiness and came up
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

// Whether a service that says whether it is ready is up, so the watch asks it
func (r *Runner) readying() bool {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.tended, func(t *tended) bool {
		_, ok := t.starter.(Readier)
		return ok && t.up && !t.stopping
	})
}

// serviceWake returns the channel that closes when a service next changes.
func (r *Runner) serviceWake() <-chan struct{} {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wake
}

// unkept reports whether this icebath's place is still to be kept, which publish tries again.
func (r *Runner) unkept() bool {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held == nil && !s.halting
}

// Wakes every wait on the services and has their state kept again. Called under the lock of the services
func (r *Runner) changed() {
	s := &r.services
	s.dirty = true
	close(s.wake)
	s.wake = make(chan struct{})
}

// Starts a run of the service, no sooner than a second after its last start: a start asked sooner is put off until then. Called under the
// lock of the services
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
	// One that says nothing of being ready is ready as it starts
	if _, ok := t.starter.(Readier); !ok {
		t.readySince = now
	}
	t.cancel, t.done = cancel, done
	t.starts++
	r.changed()
	log.Info().Str("service", t.name).Int("start", t.starts).Msg("A service started")
	go r.serve(t, ctx, done)
}

// Runs the service until its Start returned or panicked, then records how the run ended
func (r *Runner) serve(t *tended, ctx context.Context, done chan struct{}) {
	defer close(done)
	panicked, err := r.call(t, ctx)
	r.returned(t, panicked, err)
}

// Start of the service, a panic of it caught as the error it ended with, its stack in the log
func (r *Runner) call(t *tended, ctx context.Context) (panicked bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("service", t.name).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).
				Msg("A service failed with a fault")
			panicked, err = true, fmt.Errorf("%v", p)
		}
	}()
	return false, t.starter.Start(ctx, r)
}

// Records how the run ended and what comes after it: after a death of a service still wanted, the next start on the ladder; after a stop
// of a service wanted again, such as one started again, the next start at once; nothing as icebath stops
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
		end.Kind, end.Cause = EndStopped, cmp.Or(t.why, "It was asked to stop.")
	case panicked:
		// What the fault carried is quoted as the code made it, on one line, such as runtime error: index out of range
		end.Kind, end.Cause = EndPanicked, "It failed with a fault: "+strs.Sentence(cmp.Or(strs.Line(err.Error()), "it said nothing"))
	case isDown(err):
		end.Kind, end.Cause = EndDown, strs.Full(strs.Line(err.Error()))
		t.gone, t.wanted = end.Cause, false
	case err != nil:
		end.Kind, end.Cause = EndFailed, strs.Full(strs.Line(err.Error()))
	default:
		end.Kind, end.Cause = EndReturned, "It ended on its own before it was asked to stop."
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
	event.Str("service", t.name).Str("kind", end.Kind).Str("ran", strs.Rounded(ran)).Str("cause", end.Cause).Msg("A service ended")
}

// Wait before the next start of the service that died after running so long, as the ladder goes: after a run of ten seconds or more the
// ladder starts over and the start goes at once, a second after the last start having passed; else a second, then twice the wait before
// each time, never more than a minute. Called under the lock of the services
func (r *Runner) delay(t *tended, ran time.Duration) time.Duration {
	if ran >= healthyRun {
		t.backoff = 0
		return max(0, firstWait-ran)
	}
	t.backoff = min(max(firstWait, t.backoff*2), longestWait)
	return t.backoff
}

// Sets the next start of the service at the time. Called under the lock of the services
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

// Drops the next start of the service. Called under the lock of the services
func (r *Runner) unschedule(t *tended) {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.next = time.Time{}
}

// Longest the service may take to stop: its own time, else the stop wait of the settings
func (r *Runner) limit(t *tended) time.Duration {
	return max(cmp.Or(t.starter.Service().Limit, r.config.GetDuration(runnerconfig.ServiceStop)), time.Second)
}

// Why icebath ended the context of a service as it stops, as context.Cause tells it the Starter, which a stop of a person's tells apart
var ErrShutdown = errors.New("icebath stopped.")

// Ends the run of the service going on, its context ended with why as its cause, and drops its next start; its end is recorded once its
// Start returned, and a run that goes past the time it may take to stop is said in the log. Called under the lock of the services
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
			log.Warn().Str("service", t.name).Str("limit", strs.Span(limit)).Msg("A service did not stop within its time, and is left to end")
		}
	})
}

// The service of the name, nil for none. Called under the lock of the services
func (r *Runner) find(name string) *tended {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, t := range r.services.tended {
		if t.name == name {
			return t
		}
	}
	return nil
}

// Whether the service carries the chats of the source, the chat app a session came from: its Starter is the registrant whose runs have
// that source, so a chat that takes the service down or starts it again cuts itself off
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

// Refusal of a name no service has, which says the names there are
func unknownService(name string, standings []Standing) error {
	names := make([]string, 0, len(standings))
	for _, standing := range standings {
		if !slices.Contains(names, standing.Name) {
			names = append(names, standing.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("There is no service named %s, and no service runs there.", name)
	}
	return fmt.Errorf("There is no service named %s. The services are %s.", name, strs.And(names))
}

// Does what a person asks of the service: up, down, once or restart. Up and down hold for every icebath of this computer, through the
// mark in the settings folder; once and restart for this icebath, or the icebath of the process given, which is asked to and does it
// within a few seconds, as it does up, which there also brings up a service that stays down for good. What was done, a sentence
func (r *Runner) Control(name, verb string, pid int) (string, error) {
	verb = strings.ToLower(strings.TrimSpace(verb))
	if !slices.Contains(Verbs, verb) {
		return "", fmt.Errorf("A service can be asked %s, not %s.", strs.Or(Verbs), verb)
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
			// A service of another icebath alone, such as one this window does not run, is held up or down by its mark all the same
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
			return "", fmt.Errorf("%s could not be brought up for every icebath of this computer: %v.", title, err)
		}
		t.held = false
		t.wanted, t.once, t.gone, t.backoff, t.failing = true, false, "", 0, 0
		r.changed()
		if t.up {
			if t.stopping {
				return title + " starts again once it stopped.", nil
			}
			return title + " is up.", nil
		}
		r.launch(t)
		return title + " is starting.", nil
	case VerbDown:
		if err := r.mark(t.name); err != nil {
			return "", fmt.Errorf("%s could not be taken down for every icebath of this computer: %v.", title, err)
		}
		t.held = true
		t.wanted, t.once = false, false
		r.quit(t, errors.New("A person took it down."))
		r.changed()
		return title + " is going down, and stays down in every icebath of this computer until it is brought up.", nil
	case VerbOnce:
		t.wanted, t.once, t.gone = true, true, ""
		r.changed()
		if t.up {
			return title + " runs on, and is not started again once its run ends.", nil
		}
		r.launch(t)
		return title + " runs once, and is not started again once that run ends.", nil
	}
	if !t.wanted {
		return "", fmt.Errorf("%s is down, so there is nothing to start again. Bring it up instead.", title)
	}
	t.once, t.backoff, t.failing = false, 0, 0
	r.changed()
	if t.up {
		r.quit(t, errors.New("A person started it again."))
		return title + " is stopping, and starts again once it stopped.", nil
	}
	r.unschedule(t)
	r.launch(t)
	return title + " is starting.", nil
}

// Brings up or takes down a service this icebath does not run, through its mark, which the icebaths that run it follow within a few
// seconds
func (r *Runner) markOther(other Standing, verb string) (string, error) {
	if verb == VerbUp {
		if err := r.unmark(other.Name); err != nil {
			return "", fmt.Errorf("%s could not be brought up for every icebath of this computer: %v.", other.Title, err)
		}
		return other.Title + " is brought up in every icebath of this computer within a few seconds.", nil
	}
	if err := r.mark(other.Name); err != nil {
		return "", fmt.Errorf("%s could not be taken down for every icebath of this computer: %v.", other.Title, err)
	}
	return other.Title + " goes down in every icebath of this computer within a few seconds, and stays down until it is brought up.", nil
}

// Takes down the services a person took down in another icebath since the last look, and brings up those brought up there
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
			r.quit(t, errors.New("A person took it down in another icebath."))
			log.Info().Str("service", t.name).Msg("A service was taken down in another icebath")
			continue
		}
		t.wanted, t.once, t.gone, t.backoff, t.failing = true, false, "", 0, 0
		log.Info().Str("service", t.name).Msg("A service was brought up in another icebath")
		r.launch(t)
	}
}

// Asks every service that is up and says whether it is ready whether it is, outside the lock of the services, and keeps what it said:
// since when it is ready, or why not, each change said in the log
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
			log.Info().Str("service", t.name).Msg("A service is ready")
		case a.why != "" && (!t.readySince.IsZero() || t.unready != a.why):
			if !t.readySince.IsZero() {
				log.Warn().Str("service", t.name).Str("why", a.why).Msg("A service is no longer ready")
			}
			t.readySince, t.unready = time.Time{}, a.why
			r.changed()
		}
	}
}

// Why the Starter is not ready, as it says, a panic of it said as a reason of its own
func unready(readier Readier) (why string) {
	defer func() {
		if p := recover(); p != nil {
			why = "It could not say whether it is ready: " + strs.Full(fmt.Sprint(p))
		}
	}()
	return strs.Full(strs.Line(readier.Unready()))
}

// How the service stands. Called under the lock of the services, with what this icebath is and the profiles whose schedules it holds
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
	if out.Claims && t.up {
		out.Profiles = claimed
	}
	return out
}

// The services of this icebath as they stand, in the order their Starters were registered, without asking whether each is ready
func (r *Runner) here() []Standing {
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
	return out
}

// The services of this icebath as they stand now, each that says whether it is ready asked, in the order their Starters were registered
func (r *Runner) Here() []Standing {
	r.sample()
	return r.here()
}

// The services of this icebath, then those of every other icebath of this computer that uses the same settings folder, each icebath's in
// the order its Starters were registered
func (r *Runner) Services() []Standing {
	return append(r.Here(), r.others()...)
}

// Waits until the services named are up, ready or down, every one of them or any, or the context ends: how they stand then and whether
// the wait was met. Every service of the icebath is waited for when none is named; the services of another icebath are named with the
// process of that icebath
func (r *Runner) Await(ctx context.Context, names []string, until string, any bool, pid int) ([]Standing, bool, error) {
	until = strings.ToLower(strings.TrimSpace(until))
	if !slices.Contains(Untils, until) {
		return nil, false, fmt.Errorf("A wait is for services %s, not %s.", strs.Or(Untils), until)
	}
	elsewhere := pid != 0 && pid != os.Getpid()
	for {
		var standings []Standing
		// Another icebath's services are read again every little while; this one's wake the wait as they change
		var wake <-chan struct{}
		if elsewhere {
			page, _, ok := r.pageOf(pid)
			if !ok {
				return nil, false, fmt.Errorf("No icebath of process %d keeps services on this computer now.", pid)
			}
			standings = page.standings()
		} else {
			r.sample()
			standings = r.here()
			r.services.mu.Lock()
			wake = r.services.wake
			r.services.mu.Unlock()
		}
		picked := standings
		if len(names) > 0 {
			picked = nil
			for _, name := range names {
				i := slices.IndexFunc(standings, func(s Standing) bool { return s.Name == strings.ToLower(strings.TrimSpace(name)) })
				if i < 0 {
					return nil, false, unknownService(name, standings)
				}
				picked = append(picked, standings[i])
			}
		}
		met := 0
		for _, standing := range picked {
			if standing.reached(until) {
				met++
			}
		}
		if met > 0 && (any || met == len(picked)) || len(picked) == 0 {
			return picked, true, nil
		}
		select {
		case <-ctx.Done():
			return picked, false, nil
		case <-wake:
		case <-time.After(awaitPoll):
		}
	}
}

// Whether the service stands as the wait asks: up and not asked to stop, up and ready, or with no run going on
func (s Standing) reached(until string) bool {
	switch until {
	case UntilUp:
		return s.Up && !s.Stopping
	case UntilReady:
		return s.Up && s.Ready
	}
	return !s.Up
}

// Marks the stop of the services as icebath stops, so nothing starts any more, ends the watch, and parts the services into those that
// stop before the runs, the last registered first, and those the results of runs go out through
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

// Ends the run of every service of the group at once and waits for each within its time: those that did not stop in time, each as an
// error a person reads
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
