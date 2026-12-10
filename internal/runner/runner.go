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

// What starts sessions nobody types into, such as scheduled jobs or webhooks, by the name a run records as its source and what a person
// calls it
type Source struct {
	Name  string
	Title string
}

type Registrant interface {
	// Sources of the runs the registrant starts, none for one that only delivers
	Sources() []Source
}

// What drives sessions, the agent. A registrant that drives them says so by having this too
type Driver interface {
	// Sends the run's text into its session, one made for it when it names none, and waits for the reply to end
	Drive(ctx context.Context, run *Run) (Reply, error)
	// Adds the text to the session's transcript as a message of the agent with no reply to it, once the reply running is over, so the
	// person reads it when the session is shown and the agent sees it in its next reply
	Note(ctx context.Context, session, text string) error
	// Whether the session has no reply running and no message waiting for one
	Idle(session string) bool
}

// Driver that signals the end of a session's reply, so a feature waits on the signal rather than asking Idle again and again
type Quieter interface {
	// Channel closed while the session has no reply running, and closed once the reply running ends
	Quiet(session string) <-chan struct{}
}

// Registrant whose targets results are delivered to, such as a session's transcript or a file
type Deliverer interface {
	// Targets of the profile of the settings, such as those the extensions it installed bring besides the ones every profile has
	Targets(cfg *config.Config) []Target
}

// Registrant that works on its own while icebath runs, such as a scheduler or a listener, which the runner starts as icebath starts and
// keeps going. Start works until the context ends and returns nil once everything it started ended. Returning before the context ended,
// with an error or without, or panicking is it dying, and it is started again after a wait. An error made with Down keeps it down until a
// person brings it up
type Starter interface {
	// What the work is, read quickly and without waiting on anything
	Service() Service
	Start(ctx context.Context, host *Runner) error
}

// What a Starter is to a person, who reads its state and controls it by its name
type Service struct {
	// Unique across icebath, lower case letters, digits, dots and dashes, the same from one run to the next: what a user names it by and
	// what its kept state is kept under
	Name string `json:"name"`
	// What a user calls it, and what it does, a phrase
	Title string `json:"title"`
	About string `json:"about,omitempty"`
	// Longest it takes to stop once its context ended, the stop wait of the settings when zero
	Limit time.Duration `json:"limit,omitempty"`
	// Results of runs go out through it, such as the connections of the chat apps: as icebath stops it stops once the runs ended, after every
	// other service
	Last bool `json:"last,omitempty"`
	// It works on the profiles whose schedules this icebath holds the claim on, and on no other
	Claims bool `json:"claims,omitempty"`
}

// Starter that says whether it does what it is for yet, such as a listener once it took its address or the chat apps once they
// connected. One that says nothing is ready as soon as it is up
type Readier interface {
	// Why the work is not ready yet, a sentence a user reads, empty once it is. Asked while it is up, every few seconds and whenever its
	// state is read, so it answers at once and waits on nothing
	Unready() string
}

// Failure of a Starter after which it must stay down until a user brings it up, such as work that can't go on in this icebath
type down struct{ error }

func (d down) Unwrap() error { return d.error }

// The failure as one after which the Starter that returns it stays down until a user brings it up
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

// Registrant that works on a profile from its folder, such as a scheduler holding the profile's jobs: stopped before the folder moves or
// goes, its own work taking the profile up again once it is back
type Stopper interface {
	Stop(profile string) error
}

// Registrant whose jobs other features run by name, the scheduler of jobs, which a webhook fires
type Scheduler interface {
	// Jobs of the profile of the settings
	Jobs(ctx context.Context, cfg *config.Config) ([]Job, error)
	// Job of the profile an id, the start of one or a name names. An error the user reads when none or several do
	Job(ctx context.Context, cfg *config.Config, ref string) (Job, error)
	// Runs the job now, what fired it told to the agent as context of this run alone
	Fire(ctx context.Context, cfg *config.Config, ref, context string) error
	// Runs the job now for an outside event, what the event says told to the agent as context of this run alone. A run whose event the
	// strict scan of a prompt flags fails, and the failure is kept with the job
	Event(ctx context.Context, cfg *config.Config, ref, event string) error
}

// One job of the scheduler as other features see it
type Job struct {
	ID, Name, Schedule string
	// Skills each run of the job loads, by the names the job gives them, which the curator never archives or merges
	Skills []string
	// How its schedule is written: cron, interval or once, with the expression, the length between runs or the time of its one run
	Kind, Expr string
	// Zone its schedule is read in, the profile's when empty
	Zone string
	// When it runs next, zero for none. Whether it runs at all, false for one paused or done
	Next time.Time
	On   bool
}

// Registrant that offers blueprints of automations a user fills in and schedules, the scheduler's own and those of plugins
type Blueprinter interface {
	Blueprints(cfg *config.Config) []Blueprint
}

// Registrant that decides whether a reply meets a stop condition, the goal judge, which a loop asks whether it is done
type Judge interface {
	// What the judge decided of the session's reply against the condition, on the session's settings and model
	Judge(ctx context.Context, cfg *config.Config, session, condition, reply string) (Verdict, error)
}

// Registrant that drives a session on its own for a while, such as a standing goal working toward its end, which a loop's wakeup waits
// for
type Owner interface {
	// Whether the registrant drives the session now
	Owns(ctx context.Context, session string) bool
}

// Registrant whose sessions take guidance while a reply runs, the agent: a feature tells the reply running in a session something it
// reads at its next step
type Steerer interface {
	// Sends the text to the reply running in the session, read at its next step. false when no reply runs there
	Steer(ctx context.Context, session, text string) (bool, error)
}

// Registrant that follows the runs of this icebath as they end and their results as each place is delivered to or given up on, such as
// monitoring. Told from what ended the run or tried the place, outside the host's lock, so each returns at once
type Follower interface {
	// The run as recorded once it ended
	Ended(record Record)
	// A place a result of a run of the source was delivered to or given up on, as its sending stands then
	Delivered(source string, sending Sending)
}

// What a judge decided of a reply against a stop condition
type Verdict struct {
	// The condition is met
	Done bool
	// The condition can't be met as things stand
	Blocked bool
	Reason  string
}

var (
	ErrNoDriver = errors.New("Sessions are unavailable here, so the run did not start.")
	ErrNoJobs   = errors.New("Job scheduling is unavailable here, so there is no job to run.")
	ErrNoJudge  = errors.New("Nothing judges stop conditions here.")
)

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Runner
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins start runs and deliver results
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

// Every target the registrants deliver to for the profile of the settings, the first of a kind winning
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

// Every blueprint the registrants offer, in the order they were registered
func (r *Registry) Blueprints(cfg *config.Config) []Blueprint {
	var out []Blueprint
	for _, registrant := range r.all() {
		if blueprinter, ok := registrant.(Blueprinter); ok {
			out = append(out, blueprinter.Blueprints(cfg)...)
		}
	}
	return out
}

// Every registrant that works on its own, in the order they were registered
func (r *Registry) starters() []Starter {
	var out []Starter
	for _, registrant := range r.all() {
		if starter, ok := registrant.(Starter); ok {
			out = append(out, starter)
		}
	}
	return out
}

// Stops what every registrant works on of the profile
func (r *Registry) stopProfile(profile string) error {
	var errs []error
	for _, registrant := range r.all() {
		if stopper, ok := registrant.(Stopper); ok {
			errs = append(errs, stopper.Stop(profile))
		}
	}
	return errors.Join(errs...)
}

// Closes every registrant that holds something open, such as a listener, the last registered first
func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.all()) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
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

// First registrant with the capability, looked for in nested registries too
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// The one way a feature starts and drives a session no person types into: the run of a scheduled job, a webhook, a loop's wakeup or a
// background task. It holds runs to each profile's limit across every icebath, records each one's source, follows them while they run,
// keeps them in the profile's folder so every icebath lists and stops them, and delivers their results to the targets registered
type Runner struct {
	Registry
	config   *config.Config
	tools    *tools.Registry
	sessions *sessions.Registry
	terminal *terminal.Terminal

	mu sync.Mutex
	// Runs going on in this process
	live map[string]*Run
	// Wakes runs waiting for a place of their profile's limit once a run of this process let go of its place
	freed chan struct{}
	// Work going on in the background for each profile, such as a job's script before its run
	busy map[string]int
	// Results of each profile whose schedules this icebath runs waiting to be delivered, as the keeper last counted them in the queue
	retrying map[string]int
	// The ledgers of the profiles, the calls of Deliver of this icebath whose places are not all settled by their id, what wakes the keeper,
	// and when the ledger of each profile was last pruned
	ledgers ledgers
	batches map[string]*batch
	woken   chan struct{}
	pruned  map[string]time.Time
	// Work of each profile that a stop of the profile ends and waits for rather than waiting on it, such as deliveries tried again later
	scopes map[string]*scope
	// Claims on the schedules of the profiles this process runs, the asks of this window for its profile's claim, and profiles whose claim
	// is let go for a while as their folder moves
	claims map[string]func()
	wants  map[string]func()
	waived map[string]time.Time
	// This process is the long-lived server, which runs the schedules of every profile no window runs
	serving bool
	// Whether this process works on the profile. nil until Using is called
	using func(profile string) bool
	// Schedule claims are off, as in a terminal whose server did not answer
	unscheduled bool
	ctx         context.Context
	stop        context.CancelFunc
	once        sync.Once
	// The services of the Starters, kept going while icebath runs
	services supervisor
	// Work going on in the background that Close waits for, and whether Close began, after which work started is no longer waited for
	group   sync.WaitGroup
	closing bool
	// Runs read from the files of the profiles' folders, each read again only once its file changed
	readings readings
	// Why a file of this computer may not be sent on to a person, as the chat apps decide it, with the copy of the bytes they read. nil
	// until Screening hands the check over
	unsendable func(cfg *config.Config, path string) (Sendable, string)
	// Why the work of a profile waits while icebath is paused, nil until Pausing hands the emergency stop over
	holding func(profile string) string
	// listed is the list Starting last returned, and shifted closes once that list changes.
	listed  []string
	shifted chan struct{}
	// watching lists the functions that name the files Watch added.
	watching []func() []string
	// dbWatching lists the functions that name the files WatchDatabases added.
	dbWatching []func() []string
	// notices wakes the services watch when its folders or the files from Watch change. Without it the watch keeps its period alone.
	notices *fsx.Watch
	// dbNotices wakes the services watch when a file from WatchDatabases changes. It never opens those files.
	dbNotices *fsx.Watch
}

// Notices gives the services watch the file watches to wake on. The process makes them, because a watch can't run in a test's bubble.
// files comes from fsx.NewWatch and databases from fsx.NewNameWatch.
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

// Adds a registrant. A registry nested in the host reaches the host through Host
func (r *Runner) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = r
	}
	r.Registry.Register(registrant)
}

// Starts the services of every registrant that works on its own once, each kept going while icebath runs, and the keeper of the runs and
// results an icebath left behind. As the context ends the services and the runs stop in order, which Close waits for
func (r *Runner) Start(ctx context.Context) {
	r.once.Do(func() {
		context.AfterFunc(ctx, r.wind)
		r.supervise()
		r.background(func() { r.keep(r.ctx) })
	})
}

// Stops the services and the runs in order as icebath stops, waiting for each, then closes the registrants that hold something open, the
// ledgers of the profiles, and lets go of the claims on the profiles' schedules: what did not stop within its time is in what it returns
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

// Stops this icebath's services and its runs in order, once: no service starts again from the first step. The services that start work
// stop first, the last registered first, each within its time. The runs going on stop and are waited for. Then the services the results
// of runs go out through. A second call waits for the first to end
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

// Stops the runs going on and the work in the background, waiting for them to end within the time the settings give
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
	// What the stop still waits for is said every while, so a stop that runs held up is read as such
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

// How often a stop that waits for runs says what it waits for
const drainReport = 30 * time.Second

// Says in the log what the stop waits for: each run still going on, by its title and how long it has run, and how long the stop has waited
// of the most it waits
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
		Msg("icebath waits for runs to end before it stops")
}

// The driver of sessions, false when nothing drives them
func (r *Runner) Driver() (Driver, bool) {
	return capability[Driver](&r.Registry)
}

// The scheduler of jobs, ErrNoJobs when nothing schedules
func (r *Runner) Scheduler() (Scheduler, error) {
	scheduler, ok := capability[Scheduler](&r.Registry)
	if !ok {
		return nil, ErrNoJobs
	}
	return scheduler, nil
}

// What the judge decided of the session's reply against the condition, ErrNoJudge when nothing judges
func (r *Runner) Judge(ctx context.Context, cfg *config.Config, session, condition, reply string) (Verdict, error) {
	judge, ok := capability[Judge](&r.Registry)
	if !ok {
		return Verdict{}, ErrNoJudge
	}
	return judge.Judge(ctx, cfg, session, condition, reply)
}

// Whether something drives the session on its own now, such as a standing goal, false when nothing does
func (r *Runner) Owned(ctx context.Context, session string) bool {
	for _, registrant := range r.all() {
		if owner, ok := registrant.(Owner); ok && owner.Owns(ctx, session) {
			return true
		}
	}
	return false
}

// Whether the session has no reply running and no message waiting, false when nothing drives sessions
func (r *Runner) Idle(session string) bool {
	driver, ok := r.Driver()
	return ok && driver.Idle(session)
}

// Channel closed while the session has no reply running and closed once the reply running ends. A driver that does not signal it gives one
// closed when the session is idle now and nil otherwise, and with nothing driving sessions it is nil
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

// Adds the text to the session's transcript as a note of the agent
func (r *Runner) Note(ctx context.Context, session, text string) error {
	driver, ok := r.Driver()
	if !ok {
		return ErrNoDriver
	}
	return driver.Note(ctx, session, text)
}

// Sends the text to the reply running in the session, read at its next step. false when no reply runs there, ErrNoDriver when nothing
// takes guidance
func (r *Runner) Steer(ctx context.Context, session, text string) (bool, error) {
	steerer, ok := capability[Steerer](&r.Registry)
	if !ok {
		return false, ErrNoDriver
	}
	return steerer.Steer(ctx, session, text)
}

// Settings of the profile, the one in use for none
func (r *Runner) Settings(profile string) *config.Config {
	if profile == "" {
		return r.config
	}
	return r.config.In(profile)
}

// Refusal of a write of the path the tools guard, such as a file a delivery adds to. Empty when it may be written
func (r *Runner) Unwritable(cfg *config.Config, path string) string {
	return r.tools.Unwritable(cfg, path)
}

// Refusal of a read of the path the tools guard, such as a file handed to a program that asked the agent. Empty when it may be read
func (r *Runner) Unreadable(cfg *config.Config, path string) string {
	return r.tools.Unreadable(cfg, path)
}

// A file of this computer as the check let it go on to a person: a copy the profile keeps of the bytes the check read, which a sender reads
// in place of the file so the bytes sent are the bytes checked, the name of the file as it was named, which the user is shown, and its
// size
type Sendable struct {
	Path, Name string
	Size       int64
	release    func()
}

// A file let go on as the copy at the path, named as the user is shown it, of the size. Release lets the copy go
func Sent(path, name string, size int64, release func()) Sendable {
	return Sendable{Path: path, Name: name, Size: size, release: sync.OnceFunc(func() {
		if release != nil {
			release()
		}
	})}
}

// Lets the copy go once the send is done or failed for good. A second call does nothing
func (s Sendable) Release() {
	if s.release != nil {
		s.release()
	}
}

// Hands over how a file of this computer is checked before a feature sends it on to a person, such as a file a member of a room shares:
// as the chat apps check the files a reply names for a chat, the check handing back the copy of the bytes it read
func (r *Runner) Screening(check func(cfg *config.Config, path string) (Sendable, string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsendable = check
}

// The file of this computer as it may be sent on to a person from the profile of the settings, by the check Screening handed over, and the
// refusal when it may not. While no check was handed over the file is sent as it is, with nothing to let go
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

// Tells the user on the profile of the settings something in the app: the session in front of a window on that profile shows it, otherwise
// a toast, and a window on another profile never does
func (r *Runner) Tell(cfg *config.Config, text string) {
	r.sessions.TellIn(cfg.Profile(), text)
}

// The session store of the settings, which the targets of sessions and the loops of sessions look sessions up in
func (r *Runner) Store(cfg *config.Config) (sessions.Store, error) {
	return r.sessions.Of(cfg)
}
