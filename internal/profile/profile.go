package profile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/config"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Registrant cleans up feature state for a deleted profile (deleting missing state must succeed).
type Registrant interface {
	Delete(profile string) error
}

// User initializes feature state when a profile becomes active in this process. ctx is the process context Activate received, so work
// a hook waits on ends when the process stops.
type User interface {
	Use(ctx context.Context, profile string) error
}

// Stopper halts active per-profile work before a profile directory is moved, deleted, or overwritten.
type Stopper interface {
	Stop(profile string) error
}

// Holder reports why a profile directory cannot be moved or deleted right now, or empty if idle.
type Holder interface {
	Holds(profile string) string
}

// Pender is implemented by registrants holding work for a profile that starts a turn later, such as a background delegation, a
// background command whose completion is reported, or a completion notice not admitted yet. Pending names that work, empty when none.
type Pender interface {
	Pending(profile string) string
}

// Backgrounder is implemented by registrants running background work for a profile that a suspended machine would freeze. Backgrounds
// names that work, empty when none.
type Backgrounder interface {
	Backgrounds(profile string) string
}

// Freezer pauses writes to profile directories during a move or delete and returns a release callback.
// One freeze covers all profiles in the operation, so features must not re-acquire their own locks until released.
type Freezer interface {
	Freeze(profiles []string) (release func())
}

// Needer reports why a profile cannot be deleted (e.g., active room membership), or empty if unblocked.
type Needer interface {
	Needs(profile string) string
}

// Checker is implemented by Mover registrants that may refuse a profile rename. CheckMove returns nil or a
// blocking error without modifying state. It runs after profile work stops and before renaming the profile folder
// so any refusal leaves the profile intact under its original name.
type Checker interface {
	CheckMove(old, renamed string) error
}

// Mover migrates per-profile feature state when a profile is renamed, returning summary lines (moving already-migrated state must succeed).
type Mover interface {
	Move(old, renamed string) ([]string, error)
}

// Seeder populates initial feature resources in a newly created profile before handoff and returns summary lines. ctx ends with the
// request that installs the profile, or with the process when nothing else bounds the work.
type Seeder interface {
	Seed(ctx context.Context, making Making) ([]string, error)
}

// Maker carries over feature state from the originating profile into a new profile and returns summary lines.
type Maker interface {
	Made(making Making) ([]string, error)
}

// Refuser validates whether a new profile creation request is permitted before creation begins, returning a reason or empty string.
type Refuser interface {
	Refuses(making Making) string
}

// Leaver declares settings and .env variables to exclude when creating or cloning a profile.
type Leaver interface {
	Leaves(making Making) []Left
}

// Left identifies config keys and .env variables excluded from a new profile for a named feature.
type Left struct {
	Title     string
	Keys      []string
	Variables []string
}

// StoreError pairs a feature store name with the error encountered during profile deletion or rename.
type StoreError struct {
	Store string
	Err   error
}

func (e *StoreError) Error() string { return e.Store + ": " + e.Err.Error() }

func (e *StoreError) Unwrap() error { return e.Err }

// Worded is an error with a pre-formatted user-facing sentence.
type Worded string

func (w Worded) Error() string { return string(w) }

// failures flattens joined errors into individual leaf errors.
func failures(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, one := range joined.Unwrap() {
			out = append(out, failures(one)...)
		}
		return out
	}
	return []error{err}
}

// failed formats a feature store cleanup or migration error for display.
func failed(deleted bool, err error) string {
	if worded, ok := errors.AsType[Worded](err); ok {
		return string(worded)
	}
	done := "could not move to the new name"
	if deleted {
		done = "could not be removed"
	}
	if store, ok := errors.AsType[*StoreError](err); ok {
		return fmt.Sprintf("Profile data in %s %s: %s", store.Store, done, strs.Sentence(store.Err.Error()))
	}
	return fmt.Sprintf("Some profile data %s: %s", done, strs.Sentence(err.Error()))
}

// Joiner declares host sockets mounted into containers for which the image account should join the owning group.
type Joiner interface {
	Joins() []Socket
}

// Preparer runs root-level container startup tasks before dropping privileges to account, returning summary lines.
type Preparer interface {
	Prepare(account server.Account) ([]string, error)
}

// Socket describes a mounted host socket that the container image account accesses via group membership.
type Socket struct {
	Path string
	// Fallback group name created if the socket GID does not exist in /etc/group (e.g., "docker").
	Group string
	// Human-readable socket description for logs and doctor output (e.g., "the Docker socket").
	Title string
}

// Summarizer provides summary metadata (model, provider, skills) for a profile listing.
type Summarizer interface {
	Summarize(cfg *config.Config) Summary
}

// Sharer is implemented by registrants whose credentials can belong to only one profile at a time, such as a chat app's bot token.
type Sharer interface {
	// Shares lists, by title, what profile holds with a connecting credential identical to the one other holds.
	Shares(profile, other string) []string
}

// Distributor merges a file that a profile distribution ships into the installed profile instead of replacing it.
type Distributor interface {
	// Distributes reports whether the shipped file at rel (path parts inside the profile) is merged by this registrant.
	Distributes(rel []string) bool
	// Distribute merges the shipped file src into dest, the same file in profile; reason is the pause reason for items new to the
	// profile. It writes nothing when any shipped item cannot be merged.
	Distribute(ctx context.Context, profile, src, dest, reason string) error
}

// Making describes the parameters for creating a profile.
type Making struct {
	Profile string
	// Source profile cloned from, or empty when creating a fresh profile.
	Source string
	// True if all source files were copied rather than settings alone.
	All bool
	// Originating profile providing keys, accounts, and model unless Bare is true.
	Launch string
	Bare   bool
	// Isolated copies the launch profile's sign-ins into the new profile instead of borrowing the default profile's.
	Isolated bool
	// True if messaging channels were copied from Source.
	Channels bool
	// Model and provider to configure on the new profile.
	Model, Provider string
}

// Summary holds display metadata collected across features for a profile.
type Summary struct {
	Model    string
	Provider string
	// Skill names (category/name or name).
	Skills []string
}

type Registry struct {
	registrants []Registrant
	// Profiles currently undergoing a move, deletion, or overwrite in this process.
	halting sync.Mutex
	halted  map[string]bool
}

// Halted reports whether a profile operation is in progress and new work on name must wait.
func (r *Registry) Halted(name string) bool {
	r.halting.Lock()
	defer r.halting.Unlock()
	return r.halted[name]
}

// halt marks names as undergoing a profile operation.
func (r *Registry) halt(names ...string) {
	r.halting.Lock()
	defer r.halting.Unlock()
	if r.halted == nil {
		r.halted = map[string]bool{}
	}
	for _, name := range names {
		r.halted[name] = true
	}
}

// unhalt clears the operation halt mark for names.
func (r *Registry) unhalt(names ...string) {
	r.halting.Lock()
	defer r.halting.Unlock()
	for _, name := range names {
		delete(r.halted, name)
	}
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Delete(profile string) error {
	var errs []error
	for _, registrant := range r.registrants {
		errs = append(errs, registrant.Delete(profile))
	}
	return errors.Join(errs...)
}

func (r *Registry) Use(ctx context.Context, profile string) error {
	var errs []error
	for _, registrant := range r.registrants {
		if user, ok := registrant.(User); ok {
			errs = append(errs, user.Use(ctx, profile))
		}
	}
	return errors.Join(errs...)
}

func (r *Registry) Holds(profile string) string {
	for _, registrant := range r.registrants {
		if holder, ok := registrant.(Holder); ok {
			if why := holder.Holds(profile); why != "" {
				return why
			}
		}
	}
	return ""
}

// Pending returns the first work a registrant holds for profile that starts a turn later, empty when none.
func (r *Registry) Pending(profile string) string {
	for _, registrant := range r.registrants {
		if pender, ok := registrant.(Pender); ok {
			if why := pender.Pending(profile); why != "" {
				return why
			}
		}
	}
	return ""
}

// Backgrounds returns the first background work a registrant runs for profile, empty when none.
func (r *Registry) Backgrounds(profile string) string {
	for _, registrant := range r.registrants {
		if backgrounder, ok := registrant.(Backgrounder); ok {
			if why := backgrounder.Backgrounds(profile); why != "" {
				return why
			}
		}
	}
	return ""
}

func (r *Registry) Needs(profile string) string {
	for _, registrant := range r.registrants {
		if needer, ok := registrant.(Needer); ok {
			if why := needer.Needs(profile); why != "" {
				return why
			}
		}
	}
	return ""
}

func (r *Registry) Refuses(making Making) string {
	for _, registrant := range r.registrants {
		if refuser, ok := registrant.(Refuser); ok {
			if why := refuser.Refuses(making); why != "" {
				return why
			}
		}
	}
	return ""
}

func (r *Registry) Leaves(making Making) []Left {
	var left []Left
	for _, registrant := range r.registrants {
		if leaver, ok := registrant.(Leaver); ok {
			left = append(left, leaver.Leaves(making)...)
		}
	}
	return left
}

func (r *Registry) Stop(profile string) error {
	var errs []error
	for _, registrant := range r.registrants {
		if stopper, ok := registrant.(Stopper); ok {
			errs = append(errs, stopper.Stop(profile))
		}
	}
	return errors.Join(errs...)
}

// freeze pauses directory writes across all Freezer registrants and returns a release callback that unfreezes in reverse order.
func (r *Registry) freeze(profiles []string) (release func()) {
	var releases []func()
	for _, registrant := range r.registrants {
		if freezer, ok := registrant.(Freezer); ok {
			releases = append(releases, freezer.Freeze(profiles))
		}
	}
	return func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
}

// CheckMove asks every Checker registrant whether its part of a rename from old to renamed would be refused, and returns the first
// refusal.
func (r *Registry) CheckMove(old, renamed string) error {
	for _, registrant := range r.registrants {
		if checker, ok := registrant.(Checker); ok {
			if err := checker.CheckMove(old, renamed); err != nil {
				return err
			}
		}
	}
	return nil
}

// Move notifies all Mover registrants about a profile rename and returns their summary lines.
func (r *Registry) Move(old, renamed string) ([]string, error) {
	var lines []string
	var errs []error
	for _, registrant := range r.registrants {
		if mover, ok := registrant.(Mover); ok {
			said, err := mover.Move(old, renamed)
			lines = append(lines, said...)
			errs = append(errs, err)
		}
	}
	return lines, errors.Join(errs...)
}

func (r *Registry) Seed(ctx context.Context, making Making) ([]string, error) {
	var lines []string
	var errs []error
	for _, registrant := range r.registrants {
		if seeder, ok := registrant.(Seeder); ok {
			said, err := seeder.Seed(ctx, making)
			lines = append(lines, said...)
			errs = append(errs, err)
		}
	}
	return lines, errors.Join(errs...)
}

func (r *Registry) Made(making Making) ([]string, error) {
	var lines []string
	var errs []error
	for _, registrant := range r.registrants {
		if maker, ok := registrant.(Maker); ok {
			said, err := maker.Made(making)
			lines = append(lines, said...)
			errs = append(errs, err)
		}
	}
	return lines, errors.Join(errs...)
}

// Prepare runs container initialization hooks as root for account across all Preparer registrants.
func (r *Registry) Prepare(account server.Account) ([]string, error) {
	var done []string
	var errs []error
	for _, registrant := range r.registrants {
		if preparer, ok := registrant.(Preparer); ok {
			lines, err := preparer.Prepare(account)
			done = append(done, lines...)
			errs = append(errs, err)
		}
	}
	return done, errors.Join(errs...)
}

// Joins returns all host sockets declared by Joiner registrants for container group access.
func (r *Registry) Joins() []Socket {
	var out []Socket
	for _, registrant := range r.registrants {
		if joiner, ok := registrant.(Joiner); ok {
			out = append(out, joiner.Joins()...)
		}
	}
	return out
}

// Shares lists, by title and sorted, what every Sharer reports profile holds with a credential identical to other's.
func (r *Registry) Shares(profile, other string) []string {
	var out []string
	for _, registrant := range r.registrants {
		if sharer, ok := registrant.(Sharer); ok {
			out = append(out, sharer.Shares(profile, other)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// distributor returns the registrant that merges the shipped file at rel, or nil when the file is copied in place.
func (r *Registry) distributor(rel []string) Distributor {
	for _, registrant := range r.registrants {
		if distributor, ok := registrant.(Distributor); ok && distributor.Distributes(rel) {
			return distributor
		}
	}
	return nil
}

func (r *Registry) Summarize(cfg *config.Config) Summary {
	var out Summary
	for _, registrant := range r.registrants {
		if summarizer, ok := registrant.(Summarizer); ok {
			told := summarizer.Summarize(cfg)
			if out.Model == "" {
				out.Model, out.Provider = told.Model, told.Provider
			}
			out.Skills = append(out.Skills, told.Skills...)
		}
	}
	return out
}

// Profiles manages per-profile directories, settings, lifecycle hooks, and cross-process coordination.
type Profiles struct {
	Registry
	config *config.Config
	mu     sync.Mutex
	// Serializes local profile operations and applying peer journal operations.
	acting  sync.Mutex
	windows windows
	// Journal progress tracker (acts.go).
	journal following
	// Builder for spawned subprocess environments (set via Spawning).
	spawning func(cfg *config.Config, extra map[string]string) map[string]string
	// Container startup state captured by Hand.
	boot Boot
	// Set by Hand when it leaves preparing the image account's runtime folder to Runtime (boot_linux.go)
	runtimeDue bool
	// Held while Runtime prepares the runtime folder, so a concurrent call returns once the folder is ready
	runtimeMu sync.Mutex
	// The start work Load leaves for Activate (activate.go)
	start starting
	// Process registration in the shared running-process directory (set via Running).
	self *running.Self
	// Callback returning profiles with active sessions in this process (set via Working).
	working func() []string
	// Callback checking whether another process holds active work on a profile (set via Elsewhere).
	elsewhere func(profile string) string
	// Notification callback for user-visible warnings on a profile (set via Telling).
	teller func(profile, text string)
	// Callback reporting whether a live process runs a profile's schedules and chat apps (set via Serving).
	serving func(profile string) bool
	// Number of the last paste saved by CollapsePaste in this process.
	pastes atomic.Int64
}

// Serving registers the callback that reports whether a live icebath process runs a profile's schedules and chat apps.
func (p *Profiles) Serving(serving func(profile string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serving = serving
}

// Served reports whether a live icebath process runs the profile's schedules and chat apps, which own its runtime.
func (p *Profiles) Served(name string) bool {
	p.mu.Lock()
	serving := p.serving
	p.mu.Unlock()
	return serving != nil && serving(name)
}

// Running binds this process's running record and publishes its windows and journal acknowledgment in one write, which writes nothing
// while both still match the record.
func (p *Profiles) Running(self *running.Self) {
	p.mu.Lock()
	p.self = self
	p.mu.Unlock()
	acked := p.journal.acknowledged()
	p.writeWindows(func(record *running.Process) { record.Acked = acked })
}

// Self returns this process's running record, or nil before Running is called.
func (p *Profiles) Self() *running.Self {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self
}

// Elsewhere registers a callback that reports why another process blocks modifying a profile.
func (p *Profiles) Elsewhere(elsewhere func(profile string) string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.elsewhere = elsewhere
}

// Telling registers a callback that surfaces user-facing notices for a profile (or all profiles if empty).
func (p *Profiles) Telling(teller func(profile, text string)) {
	p.windows.mu.Lock()
	p.teller = teller
	p.windows.mu.Unlock()
}

// tell delivers a warning via the registered teller callback or writes it to warn.
func (p *Profiles) tell(warn io.Writer, profile, text string) {
	p.windows.mu.Lock()
	teller := p.teller
	p.windows.mu.Unlock()
	if teller != nil {
		teller(profile, text)
		return
	}
	if warn != nil {
		fmt.Fprintln(warn, "⚠ "+text)
	}
}

// Spawning registers the environment builder used for spawned subprocesses (such as git clones), the one agent commands run with.
func (p *Profiles) Spawning(env func(cfg *config.Config, extra map[string]string) map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spawning = env
}

// spawned returns the subprocess environment for cfg, or nil before Spawning is configured.
func (p *Profiles) spawned(cfg *config.Config) map[string]string {
	p.mu.Lock()
	env := p.spawning
	p.mu.Unlock()
	if env == nil {
		return nil
	}
	return env(cfg, nil)
}

func New(cfg *config.Config) *Profiles {
	p := &Profiles{config: cfg, windows: windows{using: map[string]bool{}, worked: make(chan struct{}, 1), hooks: context.Background()}}
	profileconfig.Register(cfg, p.options)
	cfg.Guard(profileconfig.Start, config.Guard{Check: p.checkOpening})
	// Junctions inside a renamed profile are set first, so every feature that moves its data afterwards reads through them.
	p.Register(joints{config: cfg})
	// Keep shell aliases updated across profile renames and deletions.
	p.Register(aliases{config: cfg})
	return p
}

// checkOpening validates the configured start profile, expanding env references. A refusal of a reference names the reference and
// never the value it expands to: a reference may name any variable of the server's process, a key or a password among them, and the
// refusal reaches whoever saved the setting, through a client on another computer or a chat app.
func (p *Profiles) checkOpening(cfg *config.Config, _ string, value any) error {
	written, _ := value.(string)
	name, _ := cfg.Expanded(value).(string)
	if value == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	canon, err := Canon(strings.TrimSpace(name))
	if err == nil && !p.Exists(canon) {
		err = missing(canon)
	}
	if err != nil && config.Referencing(written) {
		return &NotFoundError{referenced(strings.TrimSpace(written), canon != "")}
	}
	return err
}

// referenced says that the variable reference given as the start profile does not lead to a profile, without its value, and what to do.
// shaped is set when the value is a valid profile name of a profile that does not exist.
func referenced(reference string, shaped bool) string {
	if !shaped {
		return reference + " does not hold a valid profile name. Set the variable to the name of a profile /profiles lists."
	}
	return reference + " holds the name of a profile that does not exist. Create that profile with /profiles create <name>, giving the " +
		"name the variable holds, or set the variable to the name of a profile /profiles lists."
}

func (p *Profiles) options() []config.Option {
	names, _ := p.List()
	options := make([]config.Option, len(names))
	for i, name := range names {
		options[i] = config.Option{Value: name, Title: name}
	}
	return options
}

// HomeEnv is the environment variable overriding the icebath data or profile directory.
const HomeEnv = profileconfig.HomeEnv

// Home resolves the icebath data directory and any pinned profile directory from environment and system configuration.
func Home() (root, pinned string, err error) {
	h, err := home.Resolve(facts("", "", imaged()))
	if err != nil {
		return "", "", err
	}
	return h.Root, h.Pinned, nil
}

// SudoHome returns the invoking sudo user's icebath data directory if running as root via sudo and the profile exists there.
func SudoHome(root, name string) string {
	invoker := strings.TrimSpace(os.Getenv("SUDO_USER"))
	if name == "" || name == Default || invoker == "" || invoker == "root" || runtime.GOOS == "windows" || os.Geteuid() != 0 ||
		fsx.IsDir(filepath.Join(root, "profiles", name)) {
		return ""
	}
	account, err := user.Lookup(invoker)
	if err != nil || account.HomeDir == "" {
		return ""
	}
	// Resolves the user's default data directory including any suffix.
	suffix, _ := home.Suffix(os.Getenv(home.SuffixVariable))
	dir := filepath.Join(account.HomeDir, ".config", home.Name+suffix)
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(account.HomeDir, "Library", "Application Support", home.Name+suffix)
	}
	if !fsx.IsDir(filepath.Join(dir, "profiles", name)) {
		return ""
	}
	return dir
}

// Opening reads the configured start profile from dir before full initialization, returning empty when the default profile is used. It
// writes nothing: Load saves the settings backups for the run that loads.
func Opening(dir string) string {
	cfg := config.New(dir)
	defer cfg.Close()
	// The start that follows reads these settings again and tells what they warn about, so this look keeps its warnings to itself.
	cfg.Telling(func(string) {})
	cfg.Peeking()
	profileconfig.Register(cfg, nil)
	if err := cfg.Load(); err != nil {
		return ""
	}
	name := cfg.GetString(profileconfig.Start)
	if name = strings.TrimSpace(name); name == Default {
		return ""
	}
	return name
}

// Chosen returns the profile ICEBATH_HOME pins (home) or ICEBATH_PROFILE names for this server, and the variable that chose it, or empty
// strings if none.
func Chosen(home string) (name, by string) {
	for _, pick := range [][2]string{{home, HomeEnv}, {os.Getenv(profileconfig.ActiveEnv), profileconfig.ActiveEnv}} {
		if name := strings.TrimSpace(pick[0]); name != "" {
			return name, pick[1]
		}
	}
	return "", ""
}

// Load initializes configuration, creates the default profile if missing, selects the chosen or opening profile, and starts watching
// peer profile operations until Close. Start work that a run needs only once it runs something waits for Activate: User hooks for the
// profiles in use, retried cleanup for finished renames and deletes, and permissions on every folder the start does not read itself.
func (p *Profiles) Load(ctx context.Context, picked, by string, warn io.Writer) error {
	// From here the User hooks wait for Activate, even when a peer operation the watch follows would run them.
	p.windows.mu.Lock()
	p.windows.waiting = true
	p.windows.mu.Unlock()
	if err := p.load(ctx, picked, by, warn); err != nil {
		return err
	}
	// Skip prior completed operations in the journal, leaving unsettled cleanup to Activate.
	repairs := p.journal.begin(p)
	p.start.mu.Lock()
	p.start.loaded, p.start.repairs = true, repairs
	p.start.mu.Unlock()
	p.watch()
	// Saves the container startup record for peer processes.
	p.record()
	return nil
}

// load reads settings, makes the default profile folder, settles folder permissions, sets junctions and selects the start profile.
func (p *Profiles) load(ctx context.Context, picked, by string, warn io.Writer) error {
	if err := p.config.Load(); err != nil {
		return err
	}
	// Validate that all Follows targets refer to registered settings.
	if err := p.config.CheckFollows(); err != nil {
		return err
	}
	// Ensures the default profile directory exists without creating symlink targets or missing managed roots.
	if err := p.ensure(p.config.ProfileDir(Default), Settled(p.config)); err != nil {
		return refuseError(warn, err)
	}
	// Apply configured home permissions and ownership to the folders the start reads, and to the opened profile's folder before reading
	// its settings.
	h := p.settle(ctx)
	use := func(name string) error {
		p.settleOpened(h, name)
		return p.config.Use(name)
	}
	// Junctions lead to their folders again when the icebath folder was moved since the last start, before any feature reads through one.
	p.rejoin(ctx)
	if picked != "" {
		name, err := Canon(picked)
		switch {
		case err != nil:
			return refuse(warn, unpicked(by, strs.Sentence(err.Error())))
		case !p.Exists(name):
			return refuse(warn, unpicked(by, "Profile "+name+" does not exist."))
		}
		return use(name)
	}
	opening := p.Opening()
	name, err := Canon(opening)
	if err != nil || !p.Exists(name) {
		name = Default
		if err := use(name); err != nil {
			return err
		}
		// The notice reaches every session of the default profile, chat apps included, so a start profile given as a variable reference
		// is named by the reference, never by the value it expands to.
		said := "The start profile " + opening + " does not exist any more"
		if written, _ := p.config.Written(profileconfig.Start).(string); config.Referencing(written) {
			said = "The start profile " + strings.TrimSpace(written) + " leads to no profile"
		}
		p.tell(warn, name, said+", so the server started on the default profile. Pick another start profile in /profiles.")
		return nil
	}
	return use(name)
}

// unpicked formats the startup refusal message when an explicitly selected profile does not exist.
func unpicked(by, why string) string {
	if by == "" {
		// The program that runs this server in its own process named the profile.
		return why + " The program that starts this icebath server asked for it, so the server did not start. Ask for a profile that " +
			"exists, or create it with /profiles or ProfileService.Create first."
	}
	return why + " " + by + " selects it, so the icebath server did not start. Change or unset " + by + ", or start the server without " +
		"it and create the profile with /profiles or ProfileService.Create."
}

// refused signals a startup failure with its error line already written to warn, exiting with code 1.
type refused struct {
	err error
}

func (refused) Error() string { return "" }

func (r refused) Unwrap() error { return r.err }

func (refused) ExitCode() int { return 1 }

// refuse prints a startup error line to warn and returns a silent exit-1 error.
func refuse(warn io.Writer, text string) error {
	if warn != nil {
		fmt.Fprintln(warn, "✗ "+text)
	}
	return refused{}
}

// refuseError prints err to warn and wraps it in refused so callers can inspect the underlying error.
func refuseError(warn io.Writer, err error) error {
	if warn != nil {
		fmt.Fprintln(warn, "✗ "+err.Error())
	}
	return refused{err: err}
}

// Start returns the profile this process started on, tracking renames and falling back to default if deleted.
func (p *Profiles) Start() string {
	return p.config.Profile()
}

// Config returns the underlying configuration manager.
func (p *Profiles) Config() *config.Config {
	return p.config
}

// root returns the parent directory containing all profile directories.
func (p *Profiles) root() string {
	return filepath.Dir(p.config.ProfileDir(Default))
}

// List returns all profile names, with default first.
func (p *Profiles) List() ([]string, error) {
	return Names(p.config)
}

// Names returns all profile directory names under cfg, with default first (including directories with invalid names).
func Names(cfg *config.Config) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(cfg.ProfileDir(Default)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	names := []string{Default}
	for _, entry := range entries {
		if entry.IsDir() && config.Named(entry.Name()) && entry.Name() != Default {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names[1:])
	return names, nil
}

// Exists reports whether profile name exists (always true for default).
func (p *Profiles) Exists(name string) bool {
	return name == Default || p.config.Exists(name)
}

// Dir returns the directory path for profile name.
func (p *Profiles) Dir(name string) string {
	return p.config.ProfileDir(name)
}

// Check validates that profile name exists and is usable.
func (p *Profiles) Check(name string) error {
	canon, err := Canon(name)
	if err != nil {
		return err
	}
	if !p.Exists(canon) {
		return missing(canon)
	}
	return p.config.Usable(canon)
}

// SetOpening sets the start profile: the profile the server starts on and that calls naming no profile use. Default clears the setting.
func (p *Profiles) SetOpening(name string) error {
	canon, err := Canon(name)
	if err != nil {
		return err
	}
	if !p.Exists(canon) {
		return missing(canon)
	}
	var value any = canon
	if canon == Default {
		value = nil
	}
	return p.config.Set(profileconfig.Start, value)
}

// Opening returns the configured start profile, the profile the server starts on and that calls naming no profile use, or empty when the
// default profile is used.
func (p *Profiles) Opening() string {
	return strings.TrimSpace(p.config.GetString(profileconfig.Start))
}

// Split parses a leading "@profile rest" argument into profile name and remaining text.
func Split(argument string) (profile, rest string) {
	argument = strings.TrimSpace(argument)
	if !strings.HasPrefix(argument, "@") {
		return "", argument
	}
	profile, rest, _ = strings.Cut(argument[1:], " ")
	return profile, strings.TrimSpace(rest)
}

// Join formats a profile prefix and argument for Split, omitting the prefix if profile is empty.
func Join(profile, rest string) string {
	if profile == "" {
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace("@" + profile + " " + rest)
}
