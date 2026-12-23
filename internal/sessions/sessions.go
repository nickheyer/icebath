package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// ErrNotFound is returned when an operation targets a session absent from the store.
var ErrNotFound = &fault.NotFound{Entity: "session", Text: "Session not found. View your sessions with /sessions."}

// Store is the persistence contract shared across processes for sessions, transcripts, and runtime coordination.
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
	// Folders lists unique working directories recorded by sessions in profile (or all profiles if empty), optionally including archived
	// sessions, sorted by path. Blank directories are omitted.
	Folders(ctx context.Context, profile string, archived bool) ([]Folder, error)
	// SkillTitled lists titled sessions in profile (or all profiles if empty) that opened with an expanded skill, ordered newest
	// started first (up to limit, where 0 returns none and negative returns all).
	SkillTitled(ctx context.Context, profile string, limit int) ([]SkillTitled, error)
	// Capabilities returns the feature flags supported by this store implementation.
	Capabilities() Capabilities
	// Health returns the store's latched corruption state and a non-mutating health probe.
	Health() Health
	// Epochs returns the process epoch facet for fencing writes on the open store file.
	Epochs() authority.Epochs
	// Runtime returns the runtime authority facet for receipted mutations, deferred/chat picks, and retirement checks.
	Runtime() authority.Runtime
	// Ledger returns the admission ledger facet for input admission, queuing, turn claims, and settlement.
	Ledger() authority.Admissions
	// Bindings returns the receipted bindings facet for local creation receipts, API route bindings, and history read permissions.
	Bindings() authority.Bindings
	// Coordination returns cross-process coordination primitives (compression locks, turn leases, chat handoffs, and delegations).
	Coordination() authority.Coordination
	// Subagents returns persisted subagent records per profile for post-restart continuation.
	Subagents() authority.Subagents
	// Workers returns the execution and receipt ledger for idempotent worker writes.
	Workers() workers.Executions
	// Routing returns the chat routing index, peer stamps, orphan repair, and topic binding stores.
	Routing() Routing
	// Deliveries returns the outbox for pending chat replies and boot/runtime recovery sweeps.
	Deliveries() Deliveries
	// Admin returns physical store maintenance operations (stores without PhysicalAdmin return *fault.Unsupported).
	Admin() Admin
	// Subscribe returns a channel emitting batches of changed session IDs (empty batch indicates broad invalidation) until stop is called.
	Subscribe() (changes <-chan []string, stop func())
	// Database returns a process-unique identifier for the currently open database handle.
	Database() string
	// LetGo releases open file handles and cached metadata so the next operation reopens files at the path (e.g., after a restore).
	LetGo() error
}

// Folder summarizes session counts and latest activity for a working directory.
type Folder struct {
	Path     string
	Sessions int64
	// Last is the latest end time (or start time for unended sessions), or zero if no timestamp is trusted.
	Last time.Time
}

// SkillTitled describes a titled session that opened with an expanded skill.
type SkillTitled struct {
	ID, Title string
	// Source identifies who set Title (TitleDerived, TitleLLM, or TitleUser, and empty defaults to user authority).
	Source string
	// First is the text of the first user message in the conversation.
	First string
}

type Registrant interface {
	// Stores returns named session stores provided by this registrant (empty map for import-only registrants).
	Stores() map[string]Store
}

// Described provides a display title and summary for the storage choice.
type Described interface {
	Title() string
	About() string
}

type Registry struct {
	registrants []Registrant
	starts      []func(ctx context.Context)
	releases    []func(ctx context.Context, session string)
	// guards reject session writes from a request window (e.g., when owned by another window on this server).
	guards []func(ctx context.Context, session string) error
	// places selects a profile's default working directory for new sessions.
	places []func(cfg *config.Config) string
	// owning callbacks run when this process claims or releases a session.
	owning []func()
	// deleting callbacks run after sessions are deleted and committed.
	deleting []func(cfg *config.Config)
	// moves callbacks run when sessions move between profiles.
	moves []func(from, to string, ids []string)
	// automated callbacks run after the automations of a session changed.
	automated []func(session string)
	// host points to the enclosing Sessions host, or nil on the root registry.
	host *Sessions
	// backlog holds transcript messages the store could not take during an outage, set on the host's root registry.
	backlog *Backlog
	// hooks emits session lifecycle events from the root registry.
	hooks *hooks.Hooks
	// notices stores per-profile user notices displayed once per window.
	notices atomic.Pointer[server.Notices]
	// self stores this process's entry in the settings folder process registry.
	self atomic.Pointer[running.Self]
	// moving serializes per-profile sidecar file moves and deletes against concurrent file writes.
	moving sync.RWMutex
	// frozen stores the active Freeze token during multi-profile operations.
	frozen atomic.Pointer[freezing]
	// profiled reports whether a profile exists before writing profile-scoped records.
	profiled func(profile string) bool
	// filed reports whether a project ID refers to an active, unarchived local project.
	filed func(project string) bool
	// service holds the session service, through which features create, branch and delete sessions as a client's request would.
	service atomic.Pointer[served]
}

// served holds a session service handler for Registry.service.
type served struct {
	handler sessionsv1connect.SessionServiceHandler
}

// Serving records the session service, through which features create, branch and delete sessions as a client's request would.
func (r *Registry) Serving(handler sessionsv1connect.SessionServiceHandler) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Serving(handler)
		return
	}
	r.service.Store(&served{handler: handler})
}

// Service returns the session service Serving recorded, or nil before one was.
func (r *Registry) Service() sessionsv1connect.SessionServiceHandler {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Service()
	}
	if held := r.service.Load(); held != nil {
		return held.handler
	}
	return nil
}

// freezing identifies a single Freeze hold token.
type freezing struct {
	profiles []string
}

// frozenKey propagates an active Freeze token through context from Delete to Cleared.
type frozenKey struct{}

// Self returns this process's registration record, or nil if unregistered. Unregistered processes cannot own sessions.
func (r *Registry) Self() *running.Self {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Self()
	}
	return r.self.Load()
}

// Key returns this process's registration key, or empty if unregistered.
func (r *Registry) Key() string {
	if self := r.Self(); self != nil {
		return self.Key()
	}
	return ""
}

// Tell queues a one-time notice for display across all profiles.
func (r *Registry) Tell(text string) {
	r.TellIn("", text)
}

// TellIn queues a one-time notice scoped to profile.
func (r *Registry) TellIn(profile, text string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.TellIn(profile, text)
		return
	}
	if n := r.notices.Load(); n != nil {
		n.Tell(profile, text)
	}
}

// Read returns unread notices for profile and reader (or all notices when reader is empty), oldest first.
func (r *Registry) Read(profile, reader string) []string {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Read(profile, reader)
	}
	if n := r.notices.Load(); n != nil {
		return n.Read(profile, reader)
	}
	return nil
}

// Deleted fires deletion hooks and (unless reason is archived) runs OnDeleted callbacks and removes sidecar files under the moving lock.
// Callers must not hold Moving, Writing, or Freeze locks because the lock is non-reentrant.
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
	// Serialize sidecar deletion against concurrent profile moves and Writing locks.
	r.moving.Lock()
	defer r.moving.Unlock()
	r.remove(cfg, unique)
}

// Cleared runs OnDeleted callbacks and removes sidecar files after deleting all sessions in a profile, reusing any Freeze hold in ctx.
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

// remove deletes sidecar files tracked by Leaves for distinct session IDs while holding the moving lock.
func (r *Registry) remove(cfg *config.Config, ids []string) {
	for _, layout := range r.Leaves(cfg) {
		layout.Remove(ids)
	}
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// OnStart registers a background callback invoked once when a long-lived server starts.
func (r *Registry) OnStart(start func(ctx context.Context)) {
	r.starts = append(r.starts, start)
}

// OnRelease registers a callback invoked when a session is closed or deleted to free external resources (e.g., shells).
func (r *Registry) OnRelease(release func(ctx context.Context, session string)) {
	r.releases = append(r.releases, release)
}

// OnOwning registers a non-blocking callback invoked when this process claims or releases session ownership.
func (r *Registry) OnOwning(owning func()) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnOwning(owning)
		return
	}
	r.owning = append(r.owning, owning)
}

// OnDeleted registers a non-blocking callback invoked after sessions are permanently removed (not archived).
func (r *Registry) OnDeleted(deleted func(cfg *config.Config)) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnDeleted(deleted)
		return
	}
	r.deleting = append(r.deleting, deleted)
}

func (r *Registry) removed(cfg *config.Config) {
	for _, deleted := range r.deleting {
		deleted(cfg)
	}
}

// OnMoved registers a non-blocking callback invoked while the moving lock is acquired after sessions move between profiles.
func (r *Registry) OnMoved(moved func(from, to string, ids []string)) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnMoved(moved)
		return
	}
	r.moves = append(r.moves, moved)
}

// Owning notifies OnOwning callbacks after an ownership change commits.
func (r *Registry) Owning() {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Owning()
		return
	}
	for _, owning := range r.owning {
		owning()
	}
}

// Guarding registers a write guard checked for request windows before mutating session.
func (r *Registry) Guarding(guard func(ctx context.Context, session string) error) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Guarding(guard)
		return
	}
	r.guards = append(r.guards, guard)
}

// Guarded reports whether any session write guards are registered on r or its host.
func (r *Registry) Guarded() bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Guarded()
	}
	return len(r.guards) > 0
}

// Guard runs registered write guards for session, returning the first error encountered.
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

// Placing registers a callback that selects a profile's default working directory for new sessions.
func (r *Registry) Placing(place func(cfg *config.Config) string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Placing(place)
		return
	}
	r.places = append(r.places, place)
}

// Folder returns the default working directory for new sessions in cfg, falling back to the user home directory.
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

// HasProfile reports whether profile exists (returns true until a profile checker is registered).
func (r *Registry) HasProfile(profile string) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.HasProfile(profile)
	}
	return r.profiled == nil || r.profiled(profile)
}

// Filing registers a callback reporting whether a project ID refers to an active local project.
func (r *Registry) Filing(kept func(project string) bool) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Filing(kept)
		return
	}
	r.filed = kept
}

// Filed reports whether project refers to an active local project (returns true until a checker is registered).
func (r *Registry) Filed(project string) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Filed(project)
	}
	return r.filed == nil || r.filed(project)
}

// Release runs all OnRelease callbacks across this registry, its host, and nested registries.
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
		return nil, fmt.Errorf("Unknown session storage %q. Configure Storage under Session storage to an available option.", name)
	}
	return store, nil
}

// Registry.Of returns the store configured for cfg, preserving unexpanded ${NAME} references in errors.
func (r *Registry) Of(cfg *config.Config) (Store, error) {
	if store, ok := r.Stores()[cfg.GetString(sessionsconfig.Store)]; ok {
		return store, nil
	}
	return nil, r.unnamed(cfg)
}

// unnamed formats an error describing an unknown configured storage name without expanding environment variables.
func (r *Registry) unnamed(cfg *config.Config) error {
	written := strings.TrimSpace(cast.ToString(cfg.Written(sessionsconfig.Store)))
	said := fmt.Sprintf("Unknown session storage %q. Configure Storage under Session storage to an available option.", written)
	if _, setting, ok := cfg.Setting(sessionsconfig.Store); ok {
		if unset := cfg.Unset(setting, written); unset != "" {
			said += " " + unset
		}
	}
	return errors.New(said)
}

// Profile returns the config scoped to session's profile.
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

// Start runs Start on all registrants followed by OnStart callbacks asynchronously.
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
	// base is the process context for out-of-request store work, nil until Within is called.
	base context.Context
	// uploading serializes the parts of the session exports clients upload in unary calls
	uploading sync.Mutex
	// sweeping guards sweep, the timer that removes the next upload nothing used when its life is over, nil when none waits or after Close
	sweeping sync.Mutex
	sweep    *time.Timer
	// closed is set by Close, after which no sweep waits
	closed bool
}

func New(cfg *config.Config, points *hooks.Hooks) *Sessions {
	s := &Sessions{config: cfg}
	s.Registry.hooks, s.Registry.backlog = points, NewBacklog(cfg.Dir())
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

// Register adds a registrant, wiring nested registries to delegate notices, folders, releases, and deletes to the host.
func (s *Sessions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Noticing sets the shared server notice board on the root registry.
func (s *Sessions) Noticing(n *server.Notices) {
	s.Registry.notices.Store(n)
}

// Running sets the current process registration record on the root registry.
func (s *Sessions) Running(self *running.Self) {
	s.Registry.self.Store(self)
}

// Profiling registers the profile existence predicate on the root registry.
func (s *Sessions) Profiling(exists func(profile string) bool) {
	s.Registry.profiled = exists
}

// Within stores the process-level context for background store operations outside request handlers.
func (s *Sessions) Within(ctx context.Context) {
	s.base = context.WithoutCancel(ctx)
}

// outside returns the process context registered by Within, or context.Background() if unset.
func (s *Sessions) outside() context.Context {
	if s.base == nil {
		return context.Background()
	}
	return s.base
}

// Current returns the configured store for the host config.
func (s *Sessions) Current() (Store, error) {
	return s.Of(s.config)
}

// Start runs background server startup tasks once.
func (s *Sessions) Start(ctx context.Context) {
	s.once.Do(func() {
		// Write transcript rows an earlier process spooled during an outage before any turn resumes, so no newer row lands ahead of them.
		s.recoverBacklog(ctx)
		// Uploads a process that ended left behind go once their life is over.
		s.sweepUploads()
		// Detach startup watchdog leases so background server work does not mask stalled startup steps.
		s.Registry.Start(launch.WithStartup(ctx, nil))
	})
}

// Backlog returns the process's transcript backlog, which holds messages the store could not take during an outage, or nil for a
// registry that belongs to no session host. A nested registry answers with its host's backlog.
func (r *Registry) Backlog() *Backlog {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Backlog()
	}
	return r.backlog
}

// Close spools transcript rows still held in memory, so the next start writes them, then closes the registrants.
func (s *Sessions) Close() error {
	s.sweeping.Lock()
	s.closed = true
	if s.sweep != nil {
		s.sweep.Stop()
		s.sweep = nil
	}
	s.sweeping.Unlock()
	s.backlog.Spill()
	return s.Registry.Close()
}

// recoverBacklog replays spooled transcript rows into the current store, leaving files that still fail for the session's next append.
// When no store can be had, the sessions with spool files are still marked, so their next append writes those files first.
func (s *Sessions) recoverBacklog(ctx context.Context) {
	if files, _ := filepath.Glob(filepath.Join(s.backlog.spoolDir(), "pending-*.json")); len(files) == 0 {
		return
	}
	store, err := s.Current()
	if err != nil {
		log.Warn().Err(err).Msg("Spooled transcript rows wait for the session store to open")
		store = nil
	}
	written, err := s.backlog.Recover(ctx, store)
	if err != nil {
		log.Warn().Err(err).Msg("Spooled transcript rows could not be listed")
	}
	if written > 0 {
		log.Info().Int("messages", written).Msg("Wrote transcript rows spooled during an earlier outage")
	}
}

// Delete deletes all sessions, chat gateway records, and sidecar files for a deleted profile.
func (s *Sessions) Delete(profile string) error {
	store, err := s.Current()
	if err != nil {
		return err
	}
	ctx := s.outside()
	// Propagate any active Freeze token so sidecar file removal runs under the existing lock.
	if hold := s.Registry.frozen.Load(); hold != nil {
		ctx = context.WithValue(ctx, frozenKey{}, hold)
	}
	return store.Clear(ctx, profile)
}

// moveRefusal surfaces a refusal's specific detail (such as the busy session ID) while keeping the underlying refusal unwrappable.
type moveRefusal struct {
	detail string
	cause  error
}

func (r moveRefusal) Error() string { return r.detail }
func (r moveRefusal) Unwrap() error { return r.cause }

// CheckMove reports whether sessions and chat gateway records for profile old can be rekeyed to renamed
// right now (profile.Checker), before moving any profile files.
func (s *Sessions) CheckMove(old, renamed string) error {
	store, err := s.Current()
	if err != nil {
		return err
	}
	err = store.Movable(s.outside(), old, renamed)
	if refusal, ok := fault.Refused(err); ok && refusal.Detail != "" {
		return moveRefusal{detail: refusal.Detail, cause: refusal}
	}
	return err
}

// Move rekeys sessions and chat gateway records for a renamed profile (idempotent if already moved).
func (s *Sessions) Move(old, renamed string) ([]string, error) {
	store, err := s.Current()
	if err != nil {
		return nil, err
	}
	return nil, store.Rekey(s.outside(), old, renamed)
}

// Freeze acquires the sidecar file lock across multi-profile operations so concurrent sidecar writes or profile deletes do not race or
// deadlock on the non-reentrant lock.
func (s *Sessions) Freeze(profiles []string) (release func()) {
	done := s.Moving()
	hold := &freezing{profiles: slices.Clone(profiles)}
	s.Registry.frozen.Store(hold)
	return func() {
		s.Registry.frozen.CompareAndSwap(hold, nil)
		done()
	}
}

type (
	endGuardKey struct{}
)

// WithEnd returns ctx marked as ending or deleting a session, so write guards can refuse shared beside windows.
func WithEnd(ctx context.Context) context.Context {
	return context.WithValue(ctx, endGuardKey{}, true)
}

// Ending reports whether ctx carries a WithEnd mark for ending or deleting a session.
func Ending(ctx context.Context) bool {
	ending, _ := ctx.Value(endGuardKey{}).(bool)
	return ending
}
