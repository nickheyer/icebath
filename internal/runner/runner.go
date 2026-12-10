package runner

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source identifies a background run origin (such as scheduled jobs or webhooks).
type Source struct {
	Name  string
	Title string
}

type Registrant interface {
	// Sources returns the run sources owned by this registrant, or nil if it only handles deliveries or services.
	Sources() []Source
}

// Driver executes runs in agent sessions.
type Driver interface {
	// Drive executes the run's prompt in its session (creating one if empty) and returns the final Reply.
	Drive(ctx context.Context, run *Run) (Reply, error)
	// Note appends text to the session transcript as an agent note without triggering a reply once the active turn finishes.
	Note(ctx context.Context, session, text string) error
	// Idle reports whether the session has no active or queued reply.
	Idle(session string) bool
}

// Quieter is an optional Driver extension that provides a notification channel when a session finishes replying.
type Quieter interface {
	// Quiet returns a channel that is already closed if session is idle, or closes when the current reply finishes.
	Quiet(session string) <-chan struct{}
}

// Deliverer provides delivery targets for run outputs.
type Deliverer interface {
	// Targets returns the delivery destinations available for cfg.
	Targets(cfg *config.Config) []Target
}

// Starter manages a long-running background service supervised by Runner. Returning prematurely or panicking triggers an exponential
// backoff restart; returning a Down error keeps the service stopped until started manually.
type Starter interface {
	// Service returns static metadata describing this service. Must not block.
	Service() Service
	Start(ctx context.Context, host *Runner) error
}

// Service describes a supervised background service.
type Service struct {
	// Name is the unique lowercase service identifier (letters, digits, dots, and hyphens) used for control commands and markers.
	Name string `json:"name"`
	// Title and About provide user-facing display metadata.
	Title string `json:"title"`
	About string `json:"about,omitempty"`
	// Limit overrides the default shutdown wait timeout from config when positive.
	Limit time.Duration `json:"limit,omitempty"`
	// Last delays stopping this service until after active runs drain during shutdown (used by outbound delivery services).
	Last bool `json:"last,omitempty"`
	// Claims indicates this service operates only on profiles with a schedule lock held by this process.
	Claims bool `json:"claims,omitempty"`
}

// Readier is an optional Starter extension that reports service readiness.
type Readier interface {
	// Unready returns a user-facing reason why the service is not yet ready, or empty when ready. Must not block.
	Unready() string
}

// down wraps a fatal service error that disables automatic restarts until manual recovery.
type down struct{ error }

func (d down) Unwrap() error { return d.error }

// Down marks err as fatal so the service stays stopped until a user explicitly starts it.
func Down(err error) error {
	if err == nil {
		return nil
	}
	return down{err}
}

func isDown(err error) bool {
	_, ok := errors.AsType[down](err)
	return ok
}

// Stopper is notified before a profile directory is moved or deleted.
type Stopper interface {
	Stop(profile string) error
}

// Scheduler lists and triggers scheduled jobs for other features such as webhooks.
type Scheduler interface {
	// Jobs returns all configured jobs for cfg.
	Jobs(ctx context.Context, cfg *config.Config) ([]Job, error)
	// Job resolves a job by ID, ID prefix, or name.
	Job(ctx context.Context, cfg *config.Config, ref string) (Job, error)
	// Fire triggers the job immediately with context appended for this run only.
	Fire(ctx context.Context, cfg *config.Config, ref, context string) error
	// Event triggers the job for an external event payload; strict prompt-scan blocks fail and record on the job.
	Event(ctx context.Context, cfg *config.Config, ref, event string) error
}

// Job summarizes a scheduled job for external callers.
type Job struct {
	ID, Name, Schedule string
	// Skills lists pinned skill names loaded on each job run.
	Skills []string
	// Kind and Expr specify the schedule type (cron, interval, or once) and its expression.
	Kind, Expr string
	// Zone is the IANA timezone for the schedule, defaulting to the profile timezone when empty.
	Zone string
	// Next is the next scheduled run time (zero if none); On reports whether the job is enabled.
	Next time.Time
	On   bool
}

// Blueprinter provides automation templates that users can parameterize and schedule.
type Blueprinter interface {
	Blueprints(cfg *config.Config) []Blueprint
}

// Judge evaluates whether a session reply satisfies a stop condition.
type Judge interface {
	Judge(ctx context.Context, cfg *config.Config, session, condition, reply string) (Verdict, error)
}

// Owner reports whether a registrant currently owns autonomous execution for a session.
type Owner interface {
	Owns(ctx context.Context, session string) bool
}

// Steerer injects mid-turn guidance into an active session reply.
type Steerer interface {
	// Steer sends text to the active reply in session, returning false if no reply is active.
	Steer(ctx context.Context, session, text string) (bool, error)
}

// Follower receives run completion and delivery settlement callbacks outside r.mu. Implementations must return promptly.
type Follower interface {
	Ended(record Record)
	Delivered(source string, sending Sending)
}

// Verdict is the Judge decision on whether a stop condition was met.
type Verdict struct {
	Done    bool
	Blocked bool
	Reason  string
}

var (
	ErrNoDriver = errors.New("Sessions are unavailable here, so the run did not start.")
	ErrNoJobs   = errors.New("Job scheduling is unavailable here, so there is no job to run.")
	ErrNoJudge  = errors.New("No stop-condition judge is configured.")
)

type Registry struct {
	registrants []Registrant
	// host is the owning Runner for nested registries, or nil on the Runner itself.
	host *Runner
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the owning Runner for nested registries.
func (r *Registry) Host() *Runner {
	return r.host
}

func (r *Registry) Sources() []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		sources = append(sources, registrant.Sources()...)
	}
	return sources
}

// Targets returns all delivery targets for cfg in registration order, keeping the first target for each kind.
func (r *Registry) Targets(cfg *config.Config) []Target {
	var out []Target
	for _, registrant := range r.all() {
		if deliverer, ok := registrant.(Deliverer); ok {
			for _, target := range deliverer.Targets(cfg) {
				if !slices.ContainsFunc(out, func(t Target) bool { return t.Kind == target.Kind }) {
					out = append(out, target)
				}
			}
		}
	}
	return out
}

// Blueprints returns all blueprints offered by registrants in registration order.
func (r *Registry) Blueprints(cfg *config.Config) []Blueprint {
	var out []Blueprint
	for _, registrant := range r.all() {
		if blueprinter, ok := registrant.(Blueprinter); ok {
			out = append(out, blueprinter.Blueprints(cfg)...)
		}
	}
	return out
}

// starters returns all Starter registrants in registration order.
func (r *Registry) starters() []Starter {
	var out []Starter
	for _, registrant := range r.all() {
		if starter, ok := registrant.(Starter); ok {
			out = append(out, starter)
		}
	}
	return out
}

// stopProfile notifies all Stopper registrants before a profile moves or is deleted.
func (r *Registry) stopProfile(profile string) error {
	var errs []error
	for _, registrant := range r.all() {
		if stopper, ok := registrant.(Stopper); ok {
			errs = append(errs, stopper.Stop(profile))
		}
	}
	return errors.Join(errs...)
}

// Close closes all io.Closer registrants in reverse registration order.
func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.all()) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

// all flattens all registrants including nested registries.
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

// capability returns the first registrant implementing T across nested registries.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// Runner coordinates unattended runs across icebath processes, enforcing profile concurrency limits, tracking run history and ledgers,
// supervising background services, and delivering run outputs.
type Runner struct {
	Registry
	config   *config.Config
	tools    *tools.Registry
	sessions *sessions.Registry
	terminal *terminal.Terminal

	mu sync.Mutex
	// live maps active run IDs in this process.
	live map[string]*Run
	// freed broadcasts slot availability to queued runs waiting on concurrency limits.
	freed chan struct{}
	// busy counts active background tasks per profile.
	busy map[string]int
	// retrying counts pending deliveries per scheduled profile from the last keeper pass.
	retrying map[string]int
	// ledgers, batches, woken, and pruned manage profile ledgers and background delivery retries.
	ledgers ledgers
	batches map[string]*batch
	woken   chan struct{}
	pruned  map[string]time.Time
	// scopes tracks cancelable background tasks per profile.
	scopes map[string]*scope
	// claims, wants, and waived manage cross-process schedule ownership locks per profile.
	claims map[string]func()
	wants  map[string]func()
	waived map[string]time.Time
	// serving marks the long-lived server process, which claims schedules for any profile without an active terminal.
	serving bool
	// using overrides active profile detection when set via Using.
	using func(profile string) bool
	// unscheduled disables schedule claiming when connected to a remote server.
	unscheduled bool
	ctx         context.Context
	stop        context.CancelFunc
	once        sync.Once
	// services manages supervised background Starters.
	services supervisor
	// group tracks background goroutines drained during Close; closing marks shutdown onset.
	group   sync.WaitGroup
	closing bool
	// readings caches parsed run records keyed by file metadata.
	readings readings
	// unsendable holds the outbound file screening callback set by Screening.
	unsendable func(cfg *config.Config, path string) (Sendable, string)
	// holding returns the pause reason for a profile, set via Pausing.
	holding func(profile string) string
	// listed is the previous Starting slice, and shifted closes when it or watched files change.
	listed  []string
	shifted chan struct{}
	// watching and dbWatching collect file-list callbacks registered via Watch and WatchDatabases.
	watching   []func() []string
	dbWatching []func() []string
	// notices and dbNotices are file watchers passed by the process via Notices.
	notices   *fsx.Watch
	dbNotices *fsx.Watch
}

// Notices configures the file and database watchers used by the service watch loop.
func (r *Runner) Notices(files, databases *fsx.Watch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices, r.dbNotices = files, databases
}

func New(cfg *config.Config, toolset *tools.Registry, stores *sessions.Registry, shells *terminal.Terminal) *Runner {
	r := &Runner{config: cfg, tools: toolset, sessions: stores, terminal: shells, live: map[string]*Run{}, freed: make(chan struct{}),
		busy: map[string]int{}, retrying: map[string]int{}, scopes: map[string]*scope{}, claims: map[string]func(){}, wants: map[string]func(){},
		waived: map[string]time.Time{}, services: supervisor{id: strs.Random(12), wake: make(chan struct{})}, batches: map[string]*batch{},
		woken: make(chan struct{}, 1), pruned: map[string]time.Time{}}
	r.ctx, r.stop = context.WithCancel(context.Background())
	r.Registry.host = r
	runnerconfig.Register(cfg)
	stores.OnRelease(r.release)
	stores.OnStart(r.Start)
	return r
}

// Register adds a registrant, attaching the host Runner reference to nested registries.
func (r *Runner) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = r
	}
	r.Registry.Register(registrant)
}

// Start launches all Starter services and the background recovery/delivery keeper once, stopping them in order when ctx cancels.
func (r *Runner) Start(ctx context.Context) {
	r.once.Do(func() {
		context.AfterFunc(ctx, r.wind)
		r.supervise()
		r.background(func() { r.keep(r.ctx) })
	})
}

// Close shuts down services and active runs in order, closes registrants and ledgers, releases schedule claims, and returns any timeout
// errors.
func (r *Runner) Close() error {
	r.wind()
	err := errors.Join(r.services.late, r.Registry.Close(), r.closeLedgers())
	r.mu.Lock()
	for profile := range r.claims {
		r.letGo(profile)
	}
	for profile := range r.wants {
		r.letGo(profile)
	}
	r.mu.Unlock()
	return err
}

// wind performs ordered shutdown once: stopping non-Last services, draining active runs, stopping Last services, and unpublishing state.
func (r *Runner) wind() {
	r.services.wound.Do(func() {
		first, last := r.halting()
		late := r.stopEach(first)
		r.drain()
		late = append(late, r.stopEach(last)...)
		r.services.late = errors.Join(late...)
		r.unpublish()
	})
}

// drain stops active runs and waits for background work up to the configured Drain timeout.
func (r *Runner) drain() {
	r.mu.Lock()
	r.closing = true
	r.mu.Unlock()
	r.stop()
	r.mu.Lock()
	for _, run := range r.live {
		run.stop(HaltShutdown, shutdown)
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		r.group.Wait()
		close(done)
	}()
	// Periodically log remaining active runs during shutdown drain.
	began, budget := time.Now(), r.config.GetDuration(runnerconfig.Drain)
	deadline := time.After(budget)
	every := time.NewTicker(drainReport)
	defer every.Stop()
waiting:
	for {
		select {
		case <-done:
			break waiting
		case <-deadline:
			break waiting
		case <-every.C:
			r.draining(time.Since(began), budget)
		}
	}
}

// drainReport is the interval between shutdown drain progress logs.
const drainReport = 30 * time.Second

// draining logs active runs and background tasks still running during shutdown drain.
func (r *Runner) draining(waited, budget time.Duration) {
	r.mu.Lock()
	var going []string
	for _, run := range r.live {
		going = append(going, cmp.Or(run.Title, run.Source)+" ("+strs.Rounded(time.Since(run.Started))+")")
	}
	busy := 0
	for _, n := range r.busy {
		busy += n
	}
	r.mu.Unlock()
	slices.Sort(going)
	log.Info().Strs("runs", going).Int("background", busy).Str("waited", strs.Rounded(waited)).Str("most", strs.Rounded(budget)).
		Msg("Waiting for active runs to finish before shutdown")
}

// Driver returns the registered session Driver, or false if none is registered.
func (r *Runner) Driver() (Driver, bool) {
	return capability[Driver](&r.Registry)
}

// Scheduler returns the registered job Scheduler, or ErrNoJobs if unavailable.
func (r *Runner) Scheduler() (Scheduler, error) {
	scheduler, ok := capability[Scheduler](&r.Registry)
	if !ok {
		return nil, ErrNoJobs
	}
	return scheduler, nil
}

// Judge evaluates condition against reply using the registered Judge, or returns ErrNoJudge if unavailable.
func (r *Runner) Judge(ctx context.Context, cfg *config.Config, session, condition, reply string) (Verdict, error) {
	judge, ok := capability[Judge](&r.Registry)
	if !ok {
		return Verdict{}, ErrNoJudge
	}
	return judge.Judge(ctx, cfg, session, condition, reply)
}

// Owned reports whether any registered Owner currently owns autonomous work in session.
func (r *Runner) Owned(ctx context.Context, session string) bool {
	for _, registrant := range r.all() {
		if owner, ok := registrant.(Owner); ok && owner.Owns(ctx, session) {
			return true
		}
	}
	return false
}

// Idle reports whether session has no active or queued reply, or false if no Driver is registered.
func (r *Runner) Idle(session string) bool {
	driver, ok := r.Driver()
	return ok && driver.Idle(session)
}

// Quiet returns a channel that closes when session becomes idle, or nil if busy and the driver lacks Quieter.
func (r *Runner) Quiet(session string) <-chan struct{} {
	driver, ok := r.Driver()
	if !ok {
		return nil
	}
	if quieter, ok := driver.(Quieter); ok {
		return quieter.Quiet(session)
	}
	if !driver.Idle(session) {
		return nil
	}
	idle := make(chan struct{})
	close(idle)
	return idle
}

// Note appends text to session's transcript via the registered Driver.
func (r *Runner) Note(ctx context.Context, session, text string) error {
	driver, ok := r.Driver()
	if !ok {
		return ErrNoDriver
	}
	return driver.Note(ctx, session, text)
}

// Steer sends guidance text to the active reply in session, returning false if idle or ErrNoDriver if unsupported.
func (r *Runner) Steer(ctx context.Context, session, text string) (bool, error) {
	steerer, ok := capability[Steerer](&r.Registry)
	if !ok {
		return false, ErrNoDriver
	}
	return steerer.Steer(ctx, session, text)
}

// Settings returns the config for profile, or the runner's active config if profile is empty.
func (r *Runner) Settings(profile string) *config.Config {
	if profile == "" {
		return r.config
	}
	return r.config.In(profile)
}

// Unwritable returns the tool security refusal reason for writing to path, or empty if allowed.
func (r *Runner) Unwritable(cfg *config.Config, path string) string {
	return r.tools.Unwritable(cfg, path)
}

// Unreadable returns the tool security refusal reason for reading path, or empty if allowed.
func (r *Runner) Unreadable(cfg *config.Config, path string) string {
	return r.tools.Unreadable(cfg, path)
}

// Sendable represents an outbound file validated for sending, holding a temporary snapshot copy so the bytes sent match what was checked.
type Sendable struct {
	Path, Name string
	Size       int64
	release    func()
}

// Sent constructs a Sendable with a release callback invoked at most once.
func Sent(path, name string, size int64, release func()) Sendable {
	return Sendable{Path: path, Name: name, Size: size, release: sync.OnceFunc(func() {
		if release != nil {
			release()
		}
	})}
}

// Release frees the temporary file copy created for Sendable, if any.
func (s Sendable) Release() {
	if s.release != nil {
		s.release()
	}
}

// Screening registers the outbound file validation callback used by Unsendable.
func (r *Runner) Screening(check func(cfg *config.Config, path string) (Sendable, string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsendable = check
}

// Unsendable validates path for outbound delivery under cfg, returning a Sendable snapshot or a refusal reason.
func (r *Runner) Unsendable(cfg *config.Config, path string) (Sendable, string) {
	r.mu.Lock()
	check := r.unsendable
	r.mu.Unlock()
	if check == nil {
		var size int64
		if info, err := os.Stat(path); err == nil {
			size = info.Size()
		}
		return Sent(path, filepath.Base(path), size, nil), ""
	}
	return check(cfg, path)
}

// Tell displays text in windows viewing cfg's profile, or as a toast if no window is active on that profile.
func (r *Runner) Tell(cfg *config.Config, text string) {
	r.sessions.TellIn(cfg.Profile(), text)
}

// Store returns the session store for cfg.
func (r *Runner) Store(cfg *config.Config) (sessions.Store, error) {
	return r.sessions.Of(cfg)
}
