package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// ErrNotFound refuses an operation on a session that the store does not have. errors.Is matches it against every fault.NotFound and
// fault.RowMissing for a session, and a handler that returns it answers with the not found code and this sentence.
var ErrNotFound = &fault.NotFound{Entity: "session", Text: "There is no such session. Your sessions are in /sessions."}

// Store keeps sessions and their messages, and every process that opens the store shares it.
type Store interface {
	Records
	Transcripts
	Prompts
	Upkeep
	Ownership
	Compression
	Gateway
	Tallies
	Delegations
	Activity
	Labels
	Refusals
	Pages
	Rows
	Lineage
	Lifecycle
	Listing
	Searching
	Usage
	Analytics
	Timelines
	Detached
	Probes
	Housekeeping
	tools.Archives
	// Folders lists each working folder the sessions of the profile recorded, or of every profile when profile is empty, archived sessions
	// counted only when archived is set, in the order of the folders' text: the folder as the sessions keep it, how many sessions recorded
	// it, children, branches, continuations and hidden ones included, and the newest time one of them ended, a session that did not end
	// counting at its start. A folder of spaces alone is left out.
	Folders(ctx context.Context, profile string, archived bool) ([]Folder, error)
	// SkillTitled lists the titled sessions of the profile, or of every profile when profile is empty, whose conversation opened with a
	// skill expanded into the turn, as DescribeSkill reads one, each with that first message and who set its title, the newest started
	// first and at most limit of them: none for a limit of 0, every one for a negative limit.
	SkillTitled(ctx context.Context, profile string, limit int) ([]SkillTitled, error)
	// Capabilities returns the facts the store declares about itself, which callers branch on instead of on the name of the store. Each
	// flag is true only once the store does what it promises.
	Capabilities() Capabilities
	// Health returns how the store is doing: the damage state this process latched, and a probe that reads the store without creating,
	// migrating or repairing it.
	Health() Health
	// Epochs returns the facet that begins and reads the epoch of this process on the open store file. A fenced write carries the epoch
	// its process began, and the store refuses the write as stale once that epoch is retired.
	Epochs() authority.Epochs
	// Runtime returns the runtime authority over the sessions: the receipted mutation commands, which a retry with the same request id
	// replays, the deferred and chat picks, the refresh of frozen launch settings, the viewer closes, the ends that wait for the input
	// ledger, and the reads of retirement and of what a delete reaches. A fenced write carries the epoch of its process.
	Runtime() authority.Runtime
	// Ledger returns the admission ledger: every input admitted to a session with the principal who sent it, the queue of each session,
	// the claim of a queued input by a turn and the settlement of the turn. A write carries the epoch of its process.
	Ledger() authority.Admissions
	// Bindings returns the receipted bindings: the creation receipt and lineage of each local session, the route binding and declared
	// conversation key of each API session, and the bindings that decide who may read the history of a session.
	Bindings() authority.Bindings
	// Coordination returns what the processes that share the store coordinate through it: the compression lock of each session, the
	// turn lease of each conversation, the failure streaks of the chat cleanup, the handoff of a session to a chat app and the ledger of
	// background delegations.
	Coordination() authority.Coordination
	// Subagents returns the subagent records of each profile, from which a subagent continues after its run ended or its process
	// stopped.
	Subagents() authority.Subagents
	// Workers returns the ledger of executions and their receipts: the registration, reservation and adoption of each execution that
	// writes a session, and the receipt transaction that lands each write of an execution once and in order, under the epoch and
	// generation it carries.
	Workers() workers.Executions
	// Routing returns the routing index of the chat apps beside the single routes of Gateway, the chat peers of sessions, the repair
	// of sessions that lost their chat identity, and the topic tables of the chat apps.
	Routing() Routing
	// Deliveries returns the final replies owed to chats: each reply recorded before its send, marked while it is sent, and taken up
	// again by the boot and runtime sweeps after a crash, a reconnect or a refused send.
	Deliveries() Deliveries
	// Admin returns the physical operations on the store file, outside the session contracts: its holders, its health and integrity
	// probes, its journal mode, schema repair and catch-up, compaction, the repair of rows that cross profiles, copies, restores, the
	// transcript rescue and the diagnosis the doctor reads. A store whose Capabilities has no Admin refuses every verb that returns an
	// error with a *fault.Unsupported that names PhysicalAdmin.
	Admin() Admin
	// Subscribe sends session ids on the channel when this process or another creates, changes or deletes those sessions, until stop
	// runs. An empty batch means that anything may have changed.
	Subscribe() (changes <-chan []string, stop func())
	// Database returns the name for the open database. While the process runs, no other database that the store opens shares this name,
	// not even the same file opened again. The name changes when the store releases a file and when it opens a file.
	Database() string
	// LetGo releases the files that the store keeps open and the facts it learned about them, so it opens the files present at that
	// point on its next use, for example after a backup restore writes over them.
	LetGo() error
}

// Folder is one working folder that sessions recorded
type Folder struct {
	// Path is the folder as the sessions keep it
	Path string
	// Sessions counts the sessions that recorded it
	Sessions int64
	// Last is the newest time one of them ended, a session that did not end counting at its start, the zero time when none of those
	// times is trusted
	Last time.Time
}

// SkillTitled is a titled session whose conversation opened with a skill expanded into the turn, with the message the skill was expanded
// into
type SkillTitled struct {
	ID, Title string
	// Source is who set the title: TitleDerived, TitleLLM or TitleUser, a title without a source counting as the user's
	Source string
	// First is the text of the first message the user sent in the conversation
	First string
}

type Registrant interface {
	// Stores returns the stores where the registrant keeps sessions, by name. A registrant that only imports sessions from other agents
	// returns an empty map.
	Stores() map[string]Store
}

// Described is a store that describes itself in the storage picker with a title and an About text.
type Described interface {
	Title() string
	About() string
}

type Registry struct {
	registrants []Registrant
	starts      []func(ctx context.Context)
	releases    []func(ctx context.Context, session string)
	// guards refuse a session write from the request window, for example when another window on this server holds the session. The
	// host registry keeps them
	guards []func(ctx context.Context, session string) error
	// places has the functions that choose a profile's default folder for new sessions, kept by the host's own registry
	places []func(cfg *config.Config) string
	// owning has the functions that hear when this process takes a session to run or releases a session, kept by the host's own
	// registry
	owning []func()
	// deleting has the functions that run after sessions were removed from the store and the removal committed, kept by the host's own
	// registry
	deleting []func(cfg *config.Config)
	// moves has the functions that hear about sessions moved to another profile, kept by the host's own registry
	moves []func(from, to string, ids []string)
	// host is the Sessions host that contains this nested registry. It is nil when this is the host's own registry
	host *Sessions
	// hooks has the hook points in the host's own registry, which hear about sessions removed from the store
	hooks *hooks.Hooks
	// notices has the server notices for the user, by profile, and each window reads them once. It is nil until the server passes
	// them on
	notices atomic.Pointer[server.Notices]
	// self is the record for this process in the process list for the settings folder. It is nil until the host passes it on
	self atomic.Pointer[running.Self]
	// moving keeps the files beside the store in place. A move to another profile holds it alone from before the profile changes until
	// the files moved, and a write of a file beside the store holds it shared while it finds the session profile and writes. The host's
	// own registry keeps it
	moving sync.RWMutex
	// frozen is the hold on moving that Freeze took for an act on the folders of profiles, nil while no act holds the files. The host's
	// own registry keeps it
	frozen atomic.Pointer[freezing]
	// profiled tells whether a profile exists, which a store asks before it writes a record kept for one profile, so a profile removed
	// meanwhile gets nothing written. The host's own registry keeps it, and it is nil until the host passes it on
	profiled func(profile string) bool
	// filed tells whether a project id names a project this computer keeps and has not archived, which an import asks before it files a
	// session under that project
	filed func(project string) bool
}

// freezing is one hold that Freeze took, with the profiles of the act. Each hold is its own value, so a hold that ended never passes
// for the hold that holds the files now
type freezing struct {
	profiles []string
}

// frozenKey carries the hold that Freeze took down the profile delete that runs under it, from Delete to Cleared
type frozenKey struct{}

// Self returns the record for this process in the process list for the settings folder, or nil when the process has no record. A
// process without a record cannot run sessions.
func (r *Registry) Self() *running.Self {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Self()
	}
	return r.self.Load()
}

// Key returns the key for this process in the process list for the settings folder, or an empty string when the process has no
// record.
func (r *Registry) Key() string {
	if self := r.Self(); self != nil {
		return self.Key()
	}
	return ""
}

// Tell shows the user a notice once, for example about a session database that icebath set aside. Every window shows it once, and the
// command line prints it when its command ends.
func (r *Registry) Tell(text string) {
	r.TellIn("", text)
}

// TellIn shows a notice once to the user on profile, for example the result of a scheduled job. Only the windows and commands for that
// profile show it, so no profile sees the notices for another profile.
func (r *Registry) TellIn(profile, text string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.TellIn(profile, text)
		return
	}
	if n := r.notices.Load(); n != nil {
		n.Tell(profile, text)
	}
}

// Read returns the notices for the user on profile that reader, a window id, has not read, oldest first. They include the notices for
// every profile and the notices for this profile. An empty reader, for example a command, reads every notice.
func (r *Registry) Read(profile, reader string) []string {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Read(profile, reader)
	}
	if n := r.notices.Load(); n != nil {
		return n.Read(profile, reader)
	}
	return nil
}

// Deleted runs after a delete, a prune, an archive or a sweep removed sessions from the store and committed. It fires the session delete
// hooks with the settings profile, the reason and every removed id, and sets primary as the event session when the list contains it.
// Then, except after an archive, which only hides them, it runs every function registered with OnDeleted and removes every file that
// Leaves names for the removed sessions. A file that can't be removed stays and never fails the delete. The files are removed under the hold that Moving takes, so a move of the sessions to
// another profile and a write of one of their files under a Writing hold end first, and the hooks fire before it, so a slow hook never
// holds back a move or a write. The caller holds no Moving, Writing or Freeze hold, because the lock is not reentrant.
func (r *Registry) Deleted(ctx context.Context, cfg *config.Config, ids []string, reason, primary string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Deleted(ctx, cfg, ids, reason, primary)
		return
	}
	unique := distinct(ids)
	if len(unique) == 0 {
		return
	}
	if r.hooks.Has(cfg, hooks.SessionDelete) {
		event := hooks.Deleted{Session: unique[0], Reason: reason, Profile: hooks.Optional(cfg.Profile())}
		if slices.Contains(unique, primary) {
			event.Session = primary
		}
		if len(unique) > 1 {
			event.IDs = unique
		}
		r.hooks.Fire(context.WithoutCancel(ctx), cfg, event)
	}
	if reason == archived {
		return
	}
	r.removed(cfg)
	// A move to another profile carries the files before they go, and a file written for these sessions under a Writing hold goes with
	// them, or its writer finds the sessions gone
	r.moving.Lock()
	defer r.moving.Unlock()
	r.remove(cfg, unique)
}

// Cleared runs after a profile delete removed every session on the profile that cfg sets from the store and committed, and removes every
// file that Leaves names for the removed sessions, such as their set-aside messages in the folder that every profile shares. First it runs
// every function registered with OnDeleted. It fires no session delete hook, because the hooks for those sessions are settings of the
// profile, which goes with them. Called inside the hold that Freeze took for the act, which Delete passes on in ctx, it removes the files
// under that hold and takes none of its own, because a second hold on the lock would wait for itself. Otherwise it holds the files alone
// while it removes them, the way Deleted does.
func (r *Registry) Cleared(ctx context.Context, cfg *config.Config, ids []string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Cleared(ctx, cfg, ids)
		return
	}
	unique := distinct(ids)
	if len(unique) == 0 {
		return
	}
	r.removed(cfg)
	if hold, _ := ctx.Value(frozenKey{}).(*freezing); hold == nil || hold != r.frozen.Load() {
		r.moving.Lock()
		defer r.moving.Unlock()
	}
	r.remove(cfg, unique)
}

// remove deletes every file that Leaves names for the sessions in ids, which are distinct and not empty. The caller holds moving alone,
// through Deleted, Cleared or the Freeze of an act
func (r *Registry) remove(cfg *config.Config, ids []string) {
	for _, layout := range r.Leaves(cfg) {
		layout.Remove(ids)
	}
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// OnStart registers a function that runs once a long-lived server starts, for example the agent resuming cut-off turns.
func (r *Registry) OnStart(start func(ctx context.Context)) {
	r.starts = append(r.starts, start)
}

// OnRelease registers a function that runs when a session is closed or deleted and releases what the session keeps outside the store,
// for example the shell for its commands.
func (r *Registry) OnRelease(release func(ctx context.Context, session string)) {
	r.releases = append(r.releases, release)
}

// OnOwning registers a function that runs each time this process takes a session to run or releases a session, for example so the
// profiles can recompute which profiles have running sessions. The function returns at once and waits for nothing.
func (r *Registry) OnOwning(owning func()) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnOwning(owning)
		return
	}
	r.owning = append(r.owning, owning)
}

// OnDeleted registers a function that runs after a delete, a prune, a sweep or a profile delete removed sessions from the store and
// committed, with the settings of the profile that the removed sessions were on, for example the collection of the saved tool results
// that the removed sessions pointed at. It never runs after an archive, which only hides sessions. The function returns at once and
// waits for nothing.
func (r *Registry) OnDeleted(deleted func(cfg *config.Config)) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnDeleted(deleted)
		return
	}
	r.deleting = append(r.deleting, deleted)
}

// removed runs every function registered with OnDeleted with the settings of the profile that the removed sessions were on
func (r *Registry) removed(cfg *config.Config) {
	for _, deleted := range r.deleting {
		deleted(cfg)
	}
}

// OnMoved registers a function that runs each time sessions moved from one profile to another and their files followed, with the two
// profiles and the moved ids, for example so the chat apps stop routing a chat of the old profile into them. The function runs while
// the move holds the files beside the store still, so it returns at once and waits for nothing.
func (r *Registry) OnMoved(moved func(from, to string, ids []string)) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnMoved(moved)
		return
	}
	r.moves = append(r.moves, moved)
}

// Owning calls every function registered with OnOwning after this process takes a session to run or releases a session. A store calls
// it once that change is written.
func (r *Registry) Owning() {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Owning()
		return
	}
	for _, owning := range r.owning {
		owning()
	}
}

// Guarding registers a function that can refuse a session write from the request window, for example the agent gate for a session open
// in another window on this server.
func (r *Registry) Guarding(guard func(ctx context.Context, session string) error) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Guarding(guard)
		return
	}
	r.guards = append(r.guards, guard)
}

// Guard returns why the request window may not write the session, or nil when the window can write it. The error is the first refusal
// from a function registered with Guarding.
func (r *Registry) Guard(ctx context.Context, session string) error {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Guard(ctx, session)
	}
	for _, guard := range r.guards {
		if err := guard(ctx, session); err != nil {
			return err
		}
	}
	return nil
}

// Placing registers a function that chooses a profile's default folder for new sessions, such as the main folder for the profile
// project. The first function that returns a folder wins.
func (r *Registry) Placing(place func(cfg *config.Config) string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Placing(place)
		return
	}
	r.places = append(r.places, place)
}

// Folder returns the settings profile's default folder for new sessions: the first folder from a Placing function, otherwise the home
// folder.
func (r *Registry) Folder(cfg *config.Config) (string, error) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Folder(cfg)
	}
	for _, place := range r.places {
		if dir := place(cfg); dir != "" {
			return dir, nil
		}
	}
	return os.UserHomeDir()
}

// HasProfile reports whether the profile exists, which a store asks inside a write of a record kept for one profile, so a removed
// profile gets nothing created again. It answers true until the host passes on the function that knows the profiles.
func (r *Registry) HasProfile(profile string) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.HasProfile(profile)
	}
	return r.profiled == nil || r.profiled(profile)
}

// Filing registers the function that tells whether a project id names a project this computer keeps and has not archived, which an import
// asks before it files a session under that project.
func (r *Registry) Filing(kept func(project string) bool) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Filing(kept)
		return
	}
	r.filed = kept
}

// Filed reports whether the project id names a project this computer keeps and has not archived. It answers true until the host passes
// on the function that knows the projects.
func (r *Registry) Filed(project string) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Filed(project)
	}
	return r.filed == nil || r.filed(project)
}

// Release frees what the session keeps outside the store when the session is closed or deleted. It runs every function registered with
// OnRelease in this registry, in its host registry and in every registry nested in the host.
func (r *Registry) Release(ctx context.Context, session string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Release(ctx, session)
		return
	}
	r.release(ctx, session)
}

func (r *Registry) release(ctx context.Context, session string) {
	for _, release := range r.releases {
		release(ctx, session)
	}
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.release(ctx, session)
		}
	}
}

func (r *Registry) Stores() map[string]Store {
	stores := map[string]Store{}
	for _, registrant := range r.registrants {
		maps.Copy(stores, registrant.Stores())
	}
	return stores
}

func (r *Registry) Store(name string) (Store, error) {
	store, ok := r.Stores()[name]
	if !ok {
		return nil, fmt.Errorf("There is no session storage named %s. Set Storage under Session storage to an available storage.", name)
	}
	return store, nil
}

// Of, for the profile settings, returns the store that the Storage option under Session storage selects. The refusal shows the storage
// name verbatim from the settings, with any ${NAME} reference, and never the value of a variable in it.
func (r *Registry) Of(cfg *config.Config) (Store, error) {
	if store, ok := r.Stores()[cfg.GetString(sessionsconfig.Store)]; ok {
		return store, nil
	}
	return nil, r.unnamed(cfg)
}

// unnamed explains why the settings select a storage that cannot be found. It shows the storage name verbatim from the settings, with
// any ${NAME} reference, and lists the variables in it that are not set.
func (r *Registry) unnamed(cfg *config.Config) error {
	written := strings.TrimSpace(cast.ToString(cfg.Written(sessionsconfig.Store)))
	said := fmt.Sprintf("There is no session storage named %s. Set Storage under Session storage to an available storage.", written)
	if _, setting, ok := cfg.Setting(sessionsconfig.Store); ok {
		if unset := cfg.Unset(setting, written); unset != "" {
			said += " " + unset
		}
	}
	return errors.New(said)
}

// Profile returns the settings for the session profile, found in the store that the settings select.
func (r *Registry) Profile(ctx context.Context, cfg *config.Config, session string) (*config.Config, error) {
	store, err := r.Of(cfg)
	if err != nil {
		return nil, err
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return nil, err
	}
	return cfg.In(found.GetProfile()), nil
}

// Start runs when a long-lived server starts: every registrant's Start method, then the functions given to OnStart.
func (r *Registry) Start(ctx context.Context) {
	for _, registrant := range r.registrants {
		if starter, ok := registrant.(interface{ Start(ctx context.Context) }); ok {
			starter.Start(ctx)
		}
	}
	for _, start := range r.starts {
		go start(ctx)
	}
}

func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.registrants) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

type Sessions struct {
	Registry
	config  *config.Config
	once    sync.Once
	insight insighting
	// base is the process context that store work outside a request runs under, nil until Within passes it
	base context.Context
}

func New(cfg *config.Config, points *hooks.Hooks) *Sessions {
	s := &Sessions{config: cfg}
	s.Registry.hooks = points
	sessionsconfig.Register(cfg, func() []config.Option {
		var options []config.Option
		stores := s.Stores()
		for _, name := range slices.Sorted(maps.Keys(stores)) {
			option := config.Option{Value: name, Title: name}
			if described, ok := stores[name].(Described); ok {
				option.Title, option.About = described.Title(), described.About()
			}
			options = append(options, option)
		}
		return options
	})
	cfg.Guard(sessionsconfig.AutoPrune, config.Guard{Write: func(cfg *config.Config, _ string, value any) (bool, error) {
		return true, SetAutoPrune(cfg, value)
	}})
	return s
}

// Register adds a registrant. A registry nested in the host passes what it receives to the host's own registry: notices, folders,
// releases and deletes.
func (s *Sessions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Noticing passes the registry the server notices, which every window reads.
func (s *Sessions) Noticing(n *server.Notices) {
	s.Registry.notices.Store(n)
}

// Running passes the registry the record for this process, which owns every session that this process runs.
func (s *Sessions) Running(self *running.Self) {
	s.Registry.self.Store(self)
}

// Profiling passes the registry the function that tells whether a profile exists, which the stores ask before they write a record
// kept for one profile.
func (s *Sessions) Profiling(exists func(profile string) bool) {
	s.Registry.profiled = exists
}

// Within passes the process context, which store work outside a request runs under, such as a profile act caught up as the process starts
func (s *Sessions) Within(ctx context.Context) {
	s.base = context.WithoutCancel(ctx)
}

// outside returns the context of store work outside a request: the process context Within passed, or context.Background() before it
func (s *Sessions) outside() context.Context {
	if s.base == nil {
		return context.Background()
	}
	return s.base
}

// Current returns the store that keeps sessions for the host settings.
func (s *Sessions) Current() (Store, error) {
	return s.Of(s.config)
}

// Start starts the long-lived server work once.
func (s *Sessions) Start(ctx context.Context) {
	// The server work runs beside the start and never on its path, so it carries no startup watchdog whose progress leases would hide a
	// start that stalls
	s.once.Do(func() { s.Registry.Start(launch.WithStartup(ctx, nil)) })
}

// Delete deletes the sessions and the chat gateway records for a deleted profile, and the files that the deleted sessions left beside the
// store.
func (s *Sessions) Delete(profile string) error {
	store, err := s.Current()
	if err != nil {
		return err
	}
	ctx := s.outside()
	// Under the hold of an act, the store removes the files of the sessions inside that hold
	if hold := s.Registry.frozen.Load(); hold != nil {
		ctx = context.WithValue(ctx, frozenKey{}, hold)
	}
	return store.Clear(ctx, profile)
}

// Move moves the sessions and the chat gateway records for a renamed profile to its new name. Moving records that already moved does not
// fail.
func (s *Sessions) Move(old, renamed string) ([]string, error) {
	store, err := s.Current()
	if err != nil {
		return nil, err
	}
	return nil, store.Rekey(s.outside(), old, renamed)
}

// Freeze holds the files beside the store still while the folders of the profiles move or go, with the hold that a move of a session to
// another profile takes, so a line or a tree written meanwhile lands on the profile that has its session once the act is done, or finds
// its session gone. One hold covers every profile of the act, so it is taken once and never once per profile, because a second Moving on
// the same goroutine would wait on itself. A profile delete under the hold removes the files of its sessions without a hold of its own.
func (s *Sessions) Freeze(profiles []string) (release func()) {
	done := s.Moving()
	hold := &freezing{profiles: slices.Clone(profiles)}
	s.Registry.frozen.Store(hold)
	return func() {
		s.Registry.frozen.CompareAndSwap(hold, nil)
		done()
	}
}

type resumeKey struct{}

// WithResume returns a context for an app run that opens the session instead of a new session.
func WithResume(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, resumeKey{}, id)
}

// Resumed returns the id for the session to open in the app run, or an empty string when the run opens a new session.
func Resumed(ctx context.Context) string {
	id, _ := ctx.Value(resumeKey{}).(string)
	return id
}
