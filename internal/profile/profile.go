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

	"github.com/nickheyer/icebath/v2/internal/config"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a feature keeps for each profile, removed with it when it is deleted, in every process that follows the delete and again at the
// next start while the delete is not settled. Removing what is already gone is no failure
type Registrant interface {
	Delete(profile string) error
}

// What a feature does as a profile comes into use in this process: a window here is on it, a session here runs on it, or the process
// started on it
type User interface {
	Use(profile string) error
}

// What a feature runs for a profile, such as its screen or its servers, stopped before the profile's folder moves, goes or is written over,
// in this process and in every other one
type Stopper interface {
	Stop(profile string) error
}

// What a feature has under way in this process for a profile that its folder must not move or go from under, such as a reply being
// written: why it can't now, empty when nothing is
type Holder interface {
	Holds(profile string) string
}

// What a feature writes into the folders of profiles for its sessions, held still while the folders move to a new name or go, so a write
// waits and then finds its session where the act left it: the release. One hold covers every profile of the act, so it is asked for once
// for the whole act, and a feature takes none of its own holds again until the release
type Freezer interface {
	Freeze(profiles []string) (release func())
}

// What a feature counts on a profile for that a delete would leave without it, such as a room it is a member of: why the profile can't be
// deleted, empty when nothing counts on it. A rename takes nothing away, so it is asked of no rename
type Needer interface {
	Needs(profile string) string
}

// What a feature keeps under a profile's name, moved to its new name once its folder moved, in every process that follows the rename and
// again at the next start while the rename is not settled: the lines the rename reports, such as how many projects followed. Moving what
// already moved is no failure
type Mover interface {
	Move(old, renamed string) ([]string, error)
}

// What a feature puts into a profile just made before it is handed over, such as its bundled skills: lines the create reports first
type Seeder interface {
	Seed(making Making) ([]string, error)
}

// What a feature carries over into a profile just made from the profile it came from, such as its accounts or its model: lines the create
// reports after the profile's alias and keys
type Maker interface {
	Made(making Making) ([]string, error)
}

// What a feature can't let a new profile be made as asked, such as a copy that would hold the bots of chat apps connected now: why the
// create is refused, empty when it is not. Asked before anything is made
type Refuser interface {
	Refuses(making Making) string
}

// What a feature has a new profile leave behind of the profile it takes settings or keys from, such as the chat apps whose bots answer one
// profile at a time: taken out of the profile before it is in place, so no feature of it ever reads them
type Leaver interface {
	Leaves(making Making) []Left
}

// What a new profile leaves behind of one feature: the keys of its settings, the variables of the .env that set them, and the feature as a
// person calls it, such as "the chat app Telegram"
type Left struct {
	Title     string
	Keys      []string
	Variables []string
}

// Failure of a feature on one store it keeps, such as a database, which a delete or rename names
type StoreError struct {
	Store string
	Err   error
}

func (e *StoreError) Error() string { return e.Store + ": " + e.Err.Error() }

func (e *StoreError) Unwrap() error { return e.Err }

// Failure a feature words in full, said as it is
type Worded string

func (w Worded) Error() string { return string(w) }

// Each failure of a joined error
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

// Sentence of a failure of what a profile keeps elsewhere: not removed after a delete, or not moved to the new name after a rename
func failed(deleted bool, err error) string {
	if worded, ok := errors.AsType[Worded](err); ok {
		return string(worded)
	}
	done := "could not move to the new name"
	if deleted {
		done = "could not be removed"
	}
	if store, ok := errors.AsType[*StoreError](err); ok {
		return fmt.Sprintf("The profile's data in %s %s: %s", store.Store, done, strs.Sentence(store.Err.Error()))
	}
	return fmt.Sprintf("Some profile data %s: %s", done, strs.Sentence(err.Error()))
}

// What a feature needs the account of the container image to reach, such as the socket of a daemon mounted into the container, whose group
// the account joins as a process started as root prepares the container
type Joiner interface {
	Joins() []Socket
}

// What a feature does as root in the container image where the process prepares the container, before it becomes the account, such as
// linking programs into a folder of the image only root writes: what it did, as sentences, and what went wrong
type Preparer interface {
	Prepare(account server.Account) ([]string, error)
}

// A socket mounted into the container that the account of the image uses through the group that owns it
type Socket struct {
	Path string
	// Name the group of the socket is given when the image has none of its id, such as docker
	Group string
	// What it is, as the log and the doctor say it: "the Docker socket"
	Title string
}

// What a feature tells of a profile for its listing, such as the model it runs or the skills it has
type Summarizer interface {
	Summarize(cfg *config.Config) Summary
}

// What a new profile is made from
type Making struct {
	Profile string
	// Profile its settings or files were cloned from, empty for a fresh one
	Source string
	// Every file of the source was copied, not its settings alone
	All bool
	// Profile the request came from, whose keys, accounts and model a fresh profile takes unless Bare
	Launch string
	Bare   bool
	// Messaging channels of the source were copied with it
	Channels bool
	// Model to pin, with its provider
	Model, Provider string
}

// What the features tell of a profile
type Summary struct {
	Model    string
	Provider string
	// Names of the skills it has, by category/name or name
	Skills []string
}

type Registry struct {
	registrants []Registrant
	// Profiles an act is moving, removing or writing over now, from when this process stopped its work on them until the act ends
	halting sync.Mutex
	halted  map[string]bool
}

// Whether an act on the profile's folder is under way, during which nothing may start new work on the profile, such as a session's run
func (r *Registry) Halted(name string) bool {
	r.halting.Lock()
	defer r.halting.Unlock()
	return r.halted[name]
}

// Marks the profiles as under an act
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

// Marks the act on the profiles as over
func (r *Registry) unhalt(names ...string) {
	r.halting.Lock()
	defer r.halting.Unlock()
	for _, name := range names {
		delete(r.halted, name)
	}
}

func (r *Registry) Register(registrant Registrant) {
	// A rename is followed only through Move, so a registrant with a Rename of its own would never hear of one
	if _, old := registrant.(interface {
		Rename(old, renamed string) error
	}); old {
		panic(fmt.Sprintf("profile: %T follows a rename with Rename. Make it Move(old, renamed string) ([]string, error)", registrant))
	}
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Delete(profile string) error {
	var errs []error
	for _, registrant := range r.registrants {
		errs = append(errs, registrant.Delete(profile))
	}
	return errors.Join(errs...)
}

func (r *Registry) Use(profile string) error {
	var errs []error
	for _, registrant := range r.registrants {
		if user, ok := registrant.(User); ok {
			errs = append(errs, user.Use(profile))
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

// Holds still what every feature writes into the folders of the profiles while they move or go, and returns the release, which lets go
// in the reverse order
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

// Has every feature move what it keeps under the old name, the lines of those that say what they moved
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

func (r *Registry) Seed(making Making) ([]string, error) {
	var lines []string
	var errs []error
	for _, registrant := range r.registrants {
		if seeder, ok := registrant.(Seeder); ok {
			said, err := seeder.Seed(making)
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

// Has every registrant that prepares the container do so as root, for the account given: what each did, and what went wrong of each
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

// Every socket the registrants need the account of the container image to reach
func (r *Registry) Joins() []Socket {
	var out []Socket
	for _, registrant := range r.registrants {
		if joiner, ok := registrant.(Joiner); ok {
			out = append(out, joiner.Joins()...)
		}
	}
	return out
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

// Profiles of the settings folder: one folder each under profiles, holding the settings that aren't shared by all of them
type Profiles struct {
	Registry
	config *config.Config
	mu     sync.Mutex
	// Held across an act on profiles of this process and across following one another process made, so this process does one at a time
	acting  sync.Mutex
	windows windows
	// How far this process followed the journal of acts (acts.go)
	journal following
	// Environment of a program run for a profile, nil until Spawning names it
	spawning func(cfg *config.Config, extra map[string]string) map[string]string
	// What the start of this process found of the container image of icebath and made of it, kept by Hand
	boot Boot
	// This process's record among the processes of the settings folder, nil until Running hands it over
	self *running.Self
	// Profiles of the sessions this process runs, nil until Working names how they are found
	working func() []string
	// Why another process can't let the profile's folder move or go now, such as a session of it running there. nil until Elsewhere names
	// it
	elsewhere func(profile string) string
	// Tells the user on a profile, every profile for none, something once. nil until Telling names it, which leaves the warning writer
	teller func(profile, text string)
}

// Keeps the windows here and the acts on profiles this process followed in this process's record
func (p *Profiles) Running(self *running.Self) {
	p.mu.Lock()
	p.self = self
	p.mu.Unlock()
	p.writeWindows()
	p.acked(p.journal.position())
}

// This process's record, nil before Running
func (p *Profiles) Self() *running.Self {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self
}

// Names how to learn why another process can't let a profile's folder move or go now: its sessions running there, its runs
func (p *Profiles) Elsewhere(elsewhere func(profile string) string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.elsewhere = elsewhere
}

// Names how the user on a profile is told something, such as a profile picked to open with that is gone: the window on it shows it
func (p *Profiles) Telling(teller func(profile, text string)) {
	p.windows.mu.Lock()
	p.teller = teller
	p.windows.mu.Unlock()
}

// Tells the user on the profile the text, through the teller, otherwise on the writer given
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

// Spawning sets how the environment is built for a program run for a profile, such as git copying a distribution. It is built the same
// way as the terminal's command environment: the profile's variables, without the credentials that commands never see
func (p *Profiles) Spawning(env func(cfg *config.Config, extra map[string]string) map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spawning = env
}

// Environment of a program run for the profile of the settings, nil, which leaves it the variables of this machine alone, before Spawning
// named how it is made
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
	p := &Profiles{config: cfg, windows: windows{using: map[string]bool{}, worked: make(chan struct{}, 1)}}
	profileconfig.Register(cfg, p.options)
	cfg.Guard(profileconfig.Start, config.Guard{Check: p.checkOpening})
	// The shell commands that open a profile follow it in every process that follows an act
	p.Register(aliases{config: cfg})
	return p
}

// Why a profile can't be the one icebath opens with, nil when it can: a name no profile can have, or one that is not there
func (p *Profiles) checkOpening(cfg *config.Config, _ string, value any) error {
	// A name written as a reference to a variable is judged by the profile the variable names, as it is read, and a refusal of it names
	// the reference rather than the variable's value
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
		return &NotFoundError{fmt.Sprintf("%s is not an existing profile. Create it in /profiles, or set the variable to an existing profile.",
			strings.TrimSpace(written))}
	}
	return err
}

func (p *Profiles) options() []config.Option {
	names, _ := p.List()
	options := make([]config.Option, len(names))
	for i, name := range names {
		options[i] = config.Option{Value: name, Title: name}
	}
	return options
}

// Variable naming the folder of icebath's settings and profiles, or the folder of one profile in it
const HomeEnv = profileconfig.HomeEnv

// Folder of icebath's settings and profiles, the one function that names it: the one ICEBATH_HOME names, its ~ and variables expanded,
// otherwise the user's config folder's icebath with ICEBATH_DATA_DIR_SUFFIX after the name. With the profile it names when it names one
// profile's folder. Every feature, the records of the install, the uninstall and the backups follow it
func Home() (root, pinned string, err error) {
	h, err := home.Resolve(facts("", "", imaged()))
	if err != nil {
		return "", "", err
	}
	return h.Root, h.Pinned, nil
}

// Folder of icebath of the user who ran sudo, when this process runs as root under sudo and that user has the profile and this root does
// not. Empty otherwise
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
	// Named as Home names the default folder, its suffix among it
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

// Profile a new terminal of the settings folder opens with, read through settings of the folder that hold nothing else yet. Empty for the
// default one. What a start reads before it has its settings
func Opening(dir string) string {
	cfg := config.New(dir)
	defer cfg.Close()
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

// What picked the profile of a run as -p does, which a refusal of the run names
const flagPick = "-p"

// Profile picked for this run before the settings are read, and what picked it: the one -p names, otherwise the profile folder ICEBATH_HOME
// names, otherwise the one the icebath that started this one gave it. Empty when nothing picks one, so the run opens with the profile a new
// terminal opens with
func Chosen(flag, home string) (name, by string) {
	for _, pick := range [][2]string{{flag, flagPick}, {home, HomeEnv}, {os.Getenv(profileconfig.ActiveEnv), profileconfig.ActiveEnv}} {
		if name := strings.TrimSpace(pick[0]); name != "" {
			return name, pick[1]
		}
	}
	return "", ""
}

// Reads the settings, makes the default profile when it isn't there and starts this process on the profile picked for the run, which by
// says picked as Chosen tells. Otherwise on the profile a new terminal opens with. A profile picked for the run that isn't there refuses
// the start, as a mistyped name would run the wrong profile. The opening profile that is gone gives way to the default one with a warning.
// From then on this process follows the acts every process makes on profiles, until Close
func (p *Profiles) Load(ctx context.Context, picked, by string, warn io.Writer) error {
	if err := p.load(ctx, picked, by, warn); err != nil {
		return err
	}
	// Acts made before this process started are skipped, but those not settled are tried again
	p.journal.begin(p)
	p.refresh()
	p.watch()
	// The process that prepared the container keeps what its start did for the other processes of the container
	p.record()
	return nil
}

func (p *Profiles) load(ctx context.Context, picked, by string, warn io.Writer) error {
	if err := p.config.Load(); err != nil {
		return err
	}
	// Every registrant is in by now, so a Follows that names no setting is a mistake of the code
	if err := p.config.CheckFollows(); err != nil {
		return err
	}
	// Made as the home's policy asks, without creating any link target or a missing package manager's home
	if err := p.ensure(p.config.ProfileDir(Default), Settled(p.config)); err != nil {
		return refuseError(warn, err)
	}
	// The folders take the mode ICEBATH_HOME_MODE asks, and a process running as root gives them to the owner ICEBATH_UID names
	p.settle(ctx)
	if picked != "" {
		name, err := Canon(picked)
		switch {
		case err != nil:
			return refuse(warn, unpicked(by, strs.Sentence(err.Error())))
		case !p.Exists(name):
			return refuse(warn, unpicked(by, "There is no profile named "+name+"."))
		}
		return p.config.Use(name)
	}
	opening := p.Opening()
	name, err := Canon(opening)
	if err != nil || !p.Exists(name) {
		name = Default
		if err := p.config.Use(name); err != nil {
			return err
		}
		p.tell(warn, name, opening+" no longer exists, so this terminal opened on the default profile. Pick another in /profiles.")
		return nil
	}
	return p.config.Use(name)
}

// Refusal of a start on a profile picked for the run that isn't there, with the way out of what picked it
func unpicked(by, why string) string {
	if by == flagPick {
		return why + " Check the name after -p, or open icebath without it to see your profiles in /profiles."
	}
	return why + " " + by + " selects it, so icebath did not start. Change or unset " + by + ", or open icebath without it to create the profile in " +
		"/profiles."
}

// Start refused for its profile or storage, its line already said, ending the run with status 1
type refused struct {
	err error
}

func (refused) Error() string { return "" }

func (r refused) Unwrap() error { return r.err }

func (refused) ExitCode() int { return 1 }

// Says why the start is refused on a line of its own, as every refusal of a profile picked for a run is said
func refuse(warn io.Writer, text string) error {
	if warn != nil {
		fmt.Fprintln(warn, "✗ "+text)
	}
	return refused{}
}

// Says why the start is refused on a line of its own while preserving the underlying error for callers
func refuseError(warn io.Writer, err error) error {
	if warn != nil {
		fmt.Fprintln(warn, "✗ "+err.Error())
	}
	return refused{err: err}
}

// Profile this process started on, which follows it through a rename and goes back to the default one when it is deleted
func (p *Profiles) Start() string {
	return p.config.Profile()
}

// Settings icebath keeps and reads
func (p *Profiles) Config() *config.Config {
	return p.config
}

// Folder of the profiles
func (p *Profiles) root() string {
	return filepath.Dir(p.config.ProfileDir(Default))
}

// Every profile by name, the default one first
func (p *Profiles) List() ([]string, error) {
	return Names(p.config)
}

// Every profile the settings know, by name, the default one first: every folder of the profiles whose name the settings take, those whose
// name no new profile could have among them, which Info marks unusable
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

// Whether the profile is there, the default always
func (p *Profiles) Exists(name string) bool {
	return name == Default || p.config.Exists(name)
}

// Folder of the profile
func (p *Profiles) Dir(name string) string {
	return p.config.ProfileDir(name)
}

// Why a window can't be on the profile with the name, nil when it can: the checks of a switch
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

// Makes the profile the one a new terminal opens with when nothing picks one for the run, the default one by keeping none. Windows open now
// stay on their profile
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

// Opening returns the profile for a new terminal when the run does not pick a profile. It is empty, meaning the default profile, when no
// start profile is saved
func (p *Profiles) Opening() string {
	return strings.TrimSpace(p.config.GetString(profileconfig.Start))
}

// Profile a screen is opened on and the rest of its argument: a leading @name names the profile, the window's when there is none
func Split(argument string) (profile, rest string) {
	argument = strings.TrimSpace(argument)
	if !strings.HasPrefix(argument, "@") {
		return "", argument
	}
	profile, rest, _ = strings.Cut(argument[1:], " ")
	return profile, strings.TrimSpace(rest)
}

// Argument opening a screen on the profile with the rest after it, the way Split reads it; no @name for the window's profile
func Join(profile, rest string) string {
	if profile == "" {
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace("@" + profile + " " + rest)
}
