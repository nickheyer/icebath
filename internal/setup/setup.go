// Package setup manages first-run onboarding for icebath profiles, inspecting local
// state without network calls, tracking progress per profile, running verification
// checks, and resetting optional features.
package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	setupconfig "github.com/lotekrelay/icebath/v2/internal/setup/config"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// File is the profile filename storing first-run setup progress.
const File = "setup.json"

// Blanked is the step ID for the blank-slate configuration step.
const Blanked = "blank"

// Timeouts for inspecting and testing individual setup steps.
const (
	lookWait  = 5 * time.Second
	proveWait = 90 * time.Second
)

// Caller identifies the locality and calling window for a setup request.
type Caller struct {
	// Here is true when the caller runs on the server's computer and is connected for the whole settings folder (server.Here).
	Here bool
	// Window identifies the calling client window, or is empty when absent.
	Window string
}

// ErrHostOnly is returned when a remote or profile-scoped caller tries to act on a host-only setup step.
var ErrHostOnly = errors.New("This setup step applies only on the computer running the icebath server.")

// Step represents a single first-run setup step provided by a feature.
type Step struct {
	firstrun.Step
	// Look inspects machine and profile state without making network calls. Nil if no check applies.
	Look func(ctx context.Context, cfg *config.Config, caller Caller) firstrun.Found
	// Prove tests the step on user request (for example, sending a short prompt to the selected model). Nil if untested.
	Prove func(ctx context.Context, cfg *config.Config, caller Caller) (Proof, error)
	// Basis names the configuration Prove verifies when that is more than Look reports, such as the credential behind a model, so a
	// passed check stops counting once that changes (firstrun.Step.Basis). Nil goes by what Look found. Like Look, it makes no network
	// calls.
	Basis func(ctx context.Context, cfg *config.Config, caller Caller) string
}

// Proof is the outcome of running a step's Prove check.
type Proof struct {
	Worked bool
	// Said summarizes what the check observed for display to the user.
	Said string
}

// Registrant is a feature that contributes setup steps.
type Registrant interface {
	// Steps returns setup steps for cfg quickly, while slow checks belong in Step.Look.
	Steps(cfg *config.Config) []Step
}

// Steps is a static slice Registrant.
type Steps []Step

// Steps returns the steps as they are.
func (s Steps) Steps(*config.Config) []Step { return s }

// Blank describes a single feature disabled by the blank-slate step: a setting, or another change such as a marker file.
type Blank struct {
	// ID uniquely identifies a non-setting blank, and setting blanks fall back to Key when ID is empty.
	ID string
	// Key is the setting key and To is the value written by blank-slate setup. Key is empty when Apply makes the change.
	Key string
	To  any
	// Title is the feature label and Said describes its disabled state.
	Title, Said string
	// Apply disables a feature that is not a single setting, and Holds reports whether it is already disabled. Both are nil for a setting.
	Apply func(ctx context.Context, cfg *config.Config) error
	Holds func(cfg *config.Config) bool
}

// Attender is implemented by registrants with work to do for each profile when the server starts, such as noticing credentials
// that point at something not installed.
type Attender interface {
	Attend(ctx context.Context, cfg *config.Config)
}

// Blanker is implemented by registrants with features that blank-slate setup can disable.
type Blanker interface {
	Blank(cfg *config.Config) []Blank
}

// Registry holds the features that contribute setup steps.
type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Setup
}

// Register appends registrant.
func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Steps collects the steps of every registrant in registration order.
func (r *Registry) Steps(cfg *config.Config) []Step {
	var steps []Step
	for _, registrant := range r.registrants {
		steps = append(steps, registrant.Steps(cfg)...)
	}
	return steps
}

// Blank collects all Blank settings from registered features.
func (r *Registry) Blank(cfg *config.Config) []Blank {
	var blanks []Blank
	for _, registrant := range r.registrants {
		if blanker, ok := registrant.(Blanker); ok {
			blanks = append(blanks, blanker.Blank(cfg)...)
		}
	}
	return blanks
}

// Host returns the setup the registry is nested in, nil for the host's own.
func (r *Registry) Host() *Setup {
	return r.host
}

// Setup is the first run of every profile: the steps, their inspections and checks, the saved progress, and the cached answer of
// whether setup is due.
type Setup struct {
	Registry
	config *config.Config
	// mu serializes reads and writes to setup progress files.
	mu sync.Mutex
	// looking shares overlapping step inspections per profile, and proving shares verification checks per profile and step.
	looking flight[looked]
	proving flight[Proof]
	// dues caches each profile's first-run answer between changes.
	dues dues
	// lmu guards listeners and active Watch subscriptions.
	lmu       sync.Mutex
	listeners map[*listener]struct{}
	watchers  map[*watcher]struct{}
	// dmu guards desktop, the local desktop connection record.
	dmu     sync.Mutex
	desktop desktop
	// own bounds every inspection and check: it ends when the server lifetime ends or at Close, whichever comes first.
	own context.Context
	end context.CancelFunc
	// wmu guards closed, and started counts the goroutines s started, which Close waits for.
	wmu     sync.Mutex
	closed  bool
	started sync.WaitGroup
}

// errClosed refuses an inspection or a check asked for once the setup closed.
var errClosed = errors.New("The icebath server is stopping, so this setup check did not run.")

// New returns the setup of the profiles cfg serves, with the blank-slate and folder access steps of its own.
func New(cfg *config.Config) *Setup {
	setupconfig.Register(cfg)
	s := &Setup{config: cfg}
	s.own, s.end = context.WithCancel(context.Background())
	s.Registry.host = s
	s.Registry.Register(blankSlate{setup: s})
	s.Registry.Register(diskAccess{})
	return s
}

// Register adds registrant to s and links nested registries to s as host.
func (s *Setup) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// localityOf returns the flight key token for caller's host locality.
func localityOf(caller Caller) string {
	if caller.Here {
		return "here"
	}
	return "remote"
}

// spokenID returns the ID of the language the caller is answered in, or empty when ctx carries none. An inspection can word its finding
// for that language, so inspections and cached answers are kept apart by it.
func spokenID(ctx context.Context) string {
	if spoken, ok := lang.Spoken(ctx); ok {
		return spoken.ID()
	}
	return ""
}

// looked is one shared inspection: the steps it found and the cached-answer generation it began at.
type looked struct {
	steps      []firstrun.Step
	generation uint64
}

// Look inspects all visible registered setup steps concurrently within lookWait per step. Overlapping calls for one profile,
// locality, and language share one inspection, and if a caller cancels ctx early it receives nil.
func (s *Setup) Look(ctx context.Context, cfg *config.Config, caller Caller) []firstrun.Step {
	steps, _, _ := s.lookSince(ctx, cfg, caller)
	return steps
}

// lookSince is Look that also returns the cached-answer generation the inspection began at. A caller that joins an inspection already
// running gets what it found before the caller arrived, so a cached answer is kept only when no write landed since that inspection began.
// ok is false when ctx ended first and no steps came back.
func (s *Setup) lookSince(ctx context.Context, cfg *config.Config, caller Caller) (steps []firstrun.Step, generation uint64, ok bool) {
	key := cfg.Profile() + "\x00" + localityOf(caller) + "\x00" + spokenID(ctx)
	found, err := s.looking.do(ctx, s.own, s.spawn, key, func(ctx context.Context) (looked, error) {
		began := s.dues.current()
		return looked{steps: s.inspect(ctx, cfg, caller), generation: began}, nil
	})
	if err != nil {
		return nil, 0, false
	}
	return slices.Clone(found.steps), found.generation, true
}

// inspect runs every visible step's Look concurrently, omitting host-only steps for remote callers.
func (s *Setup) inspect(ctx context.Context, cfg *config.Config, caller Caller) []firstrun.Step {
	steps := s.Steps(cfg)
	visible := make([]Step, 0, len(steps))
	for _, step := range steps {
		if step.HostOnly() && !caller.Here {
			continue
		}
		visible = append(visible, step)
	}
	out := make([]firstrun.Step, len(visible))
	var group sync.WaitGroup
	for i, step := range visible {
		group.Go(func() {
			out[i] = s.inspected(ctx, cfg, caller, step)
		})
	}
	group.Wait()
	return out
}

// inspected returns step as it stands now for caller: what its Look finds and the configuration its check verifies.
func (s *Setup) inspected(ctx context.Context, cfg *config.Config, caller Caller, step Step) firstrun.Step {
	out := step.Step
	out.Proves = out.Proves || step.Prove != nil
	if step.Look != nil {
		out.Found = s.look(ctx, cfg, caller, step)
	}
	if step.Basis != nil {
		out.Basis = s.basis(ctx, cfg, caller, step)
	}
	return out
}

// basis executes step.Basis with timeout and panic recovery. It is empty when the step's configuration could not be named, which goes
// by what Look found. A Basis that outlasts the timeout runs on as work Close waits for.
func (s *Setup) basis(ctx context.Context, cfg *config.Config, caller Caller, step Step) string {
	ctx, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	done := make(chan string, 1)
	if !s.spawn(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Str("step", step.ID).Msg("Setup step configuration check panicked")
				done <- ""
			}
		}()
		done <- step.Basis(ctx, cfg, caller)
	}) {
		return ""
	}
	select {
	case named := <-done:
		return named
	case <-ctx.Done():
		return ""
	}
}

// look executes step.Look with timeout and panic recovery. A Look that outlasts the timeout runs on as work Close waits for.
func (s *Setup) look(ctx context.Context, cfg *config.Config, caller Caller, step Step) (found firstrun.Found) {
	ctx, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	done := make(chan firstrun.Found, 1)
	if !s.spawn(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Str("step", step.ID).Msg("Setup step check panicked")
				done <- firstrun.Found{Said: "Unable to inspect this step."}
			}
		}()
		done <- step.Look(ctx, cfg, caller)
	}) {
		return firstrun.Found{Said: "The icebath server is stopping, so this step was not inspected."}
	}
	select {
	case found = <-done:
		return found
	case <-ctx.Done():
		return firstrun.Found{Said: "This check timed out, so its status is unknown."}
	}
}

// spawn runs work in the background and counts it for Close. It runs nothing and reports false once s closed.
func (s *Setup) spawn(work func()) bool {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed {
		return false
	}
	s.started.Go(work)
	return true
}

// Close ends the inspections and checks still running and waits for them, so nothing of s reads or writes a profile once the server
// stopped. A check that ignores its context holds the stop until it returns.
func (s *Setup) Close() error {
	s.wmu.Lock()
	s.closed = true
	s.wmu.Unlock()
	s.end()
	s.started.Wait()
	return nil
}

// Step returns the registered step with the given ID, or false if not found.
func (s *Setup) Step(cfg *config.Config, id string) (Step, bool) {
	for _, step := range s.Steps(cfg) {
		if step.ID == id {
			return step, true
		}
	}
	return Step{}, false
}

// path returns the setup progress file path for the active profile in cfg.
func path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), File)
}

// Progress loads first-run setup progress for cfg's active profile.
func (s *Setup) Progress(cfg *config.Config) (firstrun.Progress, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return read(cfg)
}

func read(cfg *config.Config) (firstrun.Progress, error) {
	var progress firstrun.Progress
	data, err := os.ReadFile(path(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return progress, nil
	}
	if err != nil {
		return progress, fmt.Errorf("Failed to read setup progress: %w", err)
	}
	if err := json.Unmarshal(data, &progress); err != nil {
		return firstrun.Progress{}, fmt.Errorf("Setup progress in %s is unreadable, resetting setup: %w", path(cfg), err)
	}
	return progress, nil
}

func write(cfg *config.Config, progress firstrun.Progress) error {
	data, err := json.MarshalIndent(progress, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(path(cfg), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("Failed to save setup progress: %w", err)
	}
	return nil
}

// Standing inspects all visible steps and loads setup progress, falling back to empty progress if unreadable.
func (s *Setup) Standing(ctx context.Context, cfg *config.Config, caller Caller) ([]firstrun.Step, firstrun.Progress) {
	progress, err := s.Progress(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	return s.Look(ctx, cfg, caller), progress
}

// Plan builds the first-run plan from current step inspection and saved progress for caller.
func (s *Setup) Plan(ctx context.Context, cfg *config.Config, caller Caller) firstrun.Plan {
	return firstrun.Make(s.Standing(ctx, cfg, caller))
}

// Setup progress marks recorded for user actions.
const (
	// MarkView records that a step was opened.
	MarkView = "view"
	// MarkSkip records that a step waiting for the person was skipped.
	MarkSkip = "skip"
	// MarkUnskip restores a skipped step.
	MarkUnskip = "unskip"
	// MarkGone records that the person went to the step's own settings to take it.
	MarkGone = "gone"
	// MarkWay records the chosen setup mode.
	MarkWay = "way"
	// MarkFinish completes the run, so setup is no longer due until a required step goes missing.
	MarkFinish = "finish"
	// MarkAgain resets setup progress.
	MarkAgain = "again"
	// MarkOffered records that the personalization offer was shown, so it is not offered again.
	MarkOffered = "offered"
)

// Mark records a user setup action and returns the updated visible steps and progress. A step already configured or reviewed cannot be
// skipped. A run whose last waiting step the action took finishes, as MarkFinish would.
func (s *Setup) Mark(ctx context.Context, cfg *config.Config, caller Caller, mark, about string) ([]firstrun.Step, firstrun.Progress, error) {
	about = strings.TrimSpace(about)
	switch mark {
	case MarkView, MarkSkip, MarkUnskip, MarkGone:
		step, err := s.Named(cfg, caller, about)
		if err != nil {
			return nil, firstrun.Progress{}, err
		}
		if step.HostOnly() && !caller.Here {
			return nil, firstrun.Progress{}, ErrHostOnly
		}
	case MarkWay:
		if !firstrun.Way(about) {
			return nil, firstrun.Progress{}, fmt.Errorf("Setup mode %s is not one of the modes. The modes are %s.", strs.Typed(about),
				strs.And(firstrun.Ways))
		}
		about = strings.ToLower(about)
	case MarkFinish, MarkAgain:
	case MarkOffered:
		if err := offered(cfg); err != nil {
			return nil, firstrun.Progress{}, err
		}
		steps, progress := s.Standing(ctx, cfg, caller)
		return steps, progress, nil
	default:
		return nil, firstrun.Progress{}, fmt.Errorf("Setup has no action called %s.", strs.Typed(mark))
	}
	steps := s.Look(ctx, cfg, caller)
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	if mark == MarkSkip {
		if row, ok := firstrun.Make(steps, progress).Row(about); ok && (row.State == firstrun.Done || row.State == firstrun.Gone) {
			s.mu.Unlock()
			return steps, progress, fmt.Errorf("%s is already set up, so there is nothing to skip.", row.Step.Title)
		}
	}
	open := progress.Open()
	now := time.Now().UTC()
	switch mark {
	case MarkView:
		progress.View(about, now)
	case MarkSkip:
		progress.Skip(about, now)
	case MarkUnskip:
		progress.Unskip(about, now)
	case MarkGone:
		progress.Go(about, now)
	case MarkWay:
		progress.Choose(about, now)
	case MarkFinish:
		progress.Finish(now)
	case MarkAgain:
		progress.Again(now)
	}
	// A run whose last waiting step was just taken finishes, as finishing it by hand would.
	settled := false
	if mark != MarkFinish && mark != MarkAgain && progress.Open() {
		if plan := firstrun.Make(steps, progress); plan.Current == "" && !plan.Finished {
			progress.Finish(now)
			settled = true
		}
	}
	err = write(cfg, progress)
	s.mu.Unlock()
	if err == nil && (mark == MarkFinish || settled) && caller.Here {
		markUsed()
	}
	change := Change{Profile: cfg.Profile()}
	switch {
	case err != nil:
	case mark == MarkFinish && open, settled:
		change.Ended = EndFinished
	case mark == MarkAgain && open:
		change.Ended = EndReplaced
	}
	s.changed(change)
	return steps, progress, err
}

// Named returns the step called id that caller may see, or an error that lists the steps there are.
func (s *Setup) Named(cfg *config.Config, caller Caller, id string) (Step, error) {
	if step, ok := s.Step(cfg, id); ok {
		return step, nil
	}
	var ids []string
	for _, step := range s.Steps(cfg) {
		if caller.Here || !step.HostOnly() {
			ids = append(ids, step.ID)
		}
	}
	if len(ids) == 0 {
		return Step{}, fmt.Errorf("Setup step %s does not exist in this profile, which has no setup steps.", strs.Typed(id))
	}
	return Step{}, fmt.Errorf("Setup step %s does not exist in this profile. The steps are %s.", strs.Typed(id), strs.And(ids))
}

// offered records in setup.seen that the agent made the personalization offer.
func offered(cfg *config.Config) error {
	seen := cfg.GetStringSlice(setupconfig.Seen)
	if slices.Contains(seen, setupconfig.OfferProfile) {
		return nil
	}
	if err := cfg.Change(setupconfig.Seen, append(slices.Clone(seen), setupconfig.OfferProfile)); err != nil {
		return fmt.Errorf("Failed to record the personalization offer: %w", err)
	}
	return nil
}

// Reset backs up the profile settings file, rewrites it with default settings, and restarts setup.
// When caller.Here is true, the returned backupPath and summary include the server backup file path.
func (s *Setup) Reset(ctx context.Context, cfg *config.Config, caller Caller) (said, backupPath string, err error) {
	_, own := cfg.Files()
	if own == "" {
		return "", "", errors.New("Remote Config manages settings for this profile, so they cannot be reset here.")
	}
	kept, err := keep(own)
	if err != nil {
		return "", "", err
	}
	said = "Settings were already at their defaults."
	if kept != "" {
		if _, err := cfg.Rewrite(false, nil, false); err != nil {
			return "", "", fmt.Errorf("Failed to reset settings to defaults: %w", err)
		}
		if caller.Here {
			backupPath = kept
			said = "Settings were reset to defaults. The previous settings file was copied to " + kept + "."
		} else {
			said = "Settings were reset to defaults. The previous settings file was backed up on the server."
		}
	}
	if _, _, err := s.Mark(ctx, cfg, caller, MarkAgain, ""); err != nil {
		return said, backupPath, err
	}
	return said, backupPath, nil
}

// keep copies the settings file own next to itself before setup changes it, so a value the user customized can be restored from the
// copy. A copy made earlier is never overwritten. kept is empty when there is no settings file yet.
func keep(own string) (string, error) {
	data, err := os.ReadFile(own)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("Failed to read the settings file, so nothing was changed: %w", err)
	}
	base := own + ".pre-setup-" + time.Now().UTC().Format("20060102-150405")
	kept := base
	for n := 2; fsx.Lexists(kept); n++ {
		kept = base + "-" + strconv.Itoa(n)
	}
	if err := fsx.Write(kept, data, 0o600); err != nil {
		return "", fmt.Errorf("Failed to back up the settings file, so nothing was changed: %w", err)
	}
	return kept, nil
}

// Prove runs the verification check for step id within proveWait and saves the result. Overlapping checks of one step in one profile
// share one run.
func (s *Setup) Prove(ctx context.Context, cfg *config.Config, caller Caller, id string) (Proof, error) {
	step, err := s.Named(cfg, caller, strings.TrimSpace(id))
	if err != nil {
		return Proof{}, err
	}
	if step.HostOnly() && !caller.Here {
		return Proof{}, ErrHostOnly
	}
	if step.Prove == nil {
		return Proof{}, fmt.Errorf("%s has no check to run.", step.Title)
	}
	key := cfg.Profile() + "\x00" + id + "\x00" + localityOf(caller)
	return s.proving.do(ctx, s.own, s.spawn, key, func(ctx context.Context) (Proof, error) {
		return s.prove(ctx, cfg, caller, step)
	})
}

// prove runs step's check within proveWait and records whether it worked.
func (s *Setup) prove(ctx context.Context, cfg *config.Config, caller Caller, step Step) (Proof, error) {
	id := step.ID
	tried, cancel := context.WithTimeout(ctx, proveWait)
	defer cancel()
	proof, probeErr := step.Prove(tried, cfg, caller)
	if errors.Is(probeErr, ErrHostOnly) {
		return Proof{}, ErrHostOnly
	}
	if probeErr != nil {
		proof = Proof{Said: strs.Full(probeErr.Error())}
	}
	if errors.Is(tried.Err(), context.DeadlineExceeded) && !proof.Worked {
		proof.Said = strings.TrimSpace(proof.Said + " Check timed out after " + proveWait.String() + ".")
	}
	// The proof counts for the configuration the step has once the check ran, which a check that starts a service changes itself.
	configured := ""
	if proof.Worked {
		configured = s.inspected(ctx, cfg, caller, step).Configured()
	}
	s.mu.Lock()
	progress, readErr := read(cfg)
	if readErr != nil {
		log.Warn().Err(readErr).Msg("Treating unreadable setup progress as empty")
	}
	progress.Prove(id, configured, proof.Worked, time.Now().UTC())
	writeErr := write(cfg, progress)
	s.mu.Unlock()
	s.changed(Change{Profile: cfg.Profile()})
	if writeErr != nil {
		return proof, writeErr
	}
	return proof, nil
}

// Blanks returns blank-slate entries whose setting keys are registered in cfg, and those that make their own change.
func (s *Setup) Blanks(cfg *config.Config) []Blank {
	var out []Blank
	for _, blank := range s.Blank(cfg) {
		if _, _, known := cfg.Setting(blank.Key); known || blank.Key == "" && blank.Apply != nil {
			out = append(out, blank)
		}
	}
	return out
}

// Held reports whether cfg already matches the blank-slate target value for b.
func (b Blank) Held(cfg *config.Config) bool {
	if b.Holds != nil {
		return b.Holds(cfg)
	}
	if b.Key == "" {
		return false
	}
	held, err := json.Marshal(cfg.Get(b.Key))
	if err != nil {
		return false
	}
	to, err := json.Marshal(b.To)
	if err != nil {
		return reflect.DeepEqual(cfg.Get(b.Key), b.To)
	}
	return string(held) == string(to)
}

// Blankout applies all blank-slate settings for cfg and marks the blank step visited on full success.
// When caller.Here is true, the returned backupPath and summary include the server backup file path.
func (s *Setup) Blankout(ctx context.Context, cfg *config.Config, caller Caller) (said, backupPath string, err error) {
	blanks := slices.DeleteFunc(s.Blanks(cfg), func(blank Blank) bool { return blank.Held(cfg) })
	// Setup copies the settings file before it changes settings, so a value the user customized can be restored.
	kept := ""
	if _, own := cfg.Files(); own != "" && slices.ContainsFunc(blanks, func(blank Blank) bool { return blank.Apply == nil }) {
		var keepErr error
		if kept, keepErr = keep(own); keepErr != nil {
			return "", "", keepErr
		}
	}
	var changed []string
	var errs []error
	for _, blank := range blanks {
		if blank.Apply != nil {
			if applyErr := blank.Apply(ctx, cfg); applyErr != nil {
				errs = append(errs, fmt.Errorf("%s could not be changed: %w", blank.Title, applyErr))
				continue
			}
		} else if changeErr := cfg.Change(blank.Key, blank.To); changeErr != nil {
			errs = append(errs, fmt.Errorf("%s could not be changed: %w", blank.Title, changeErr))
			continue
		}
		changed = append(changed, blank.Title+" "+blank.Said)
	}
	said = "Nothing left to disable."
	if len(changed) > 0 {
		said = "Disabled optional features: " + strs.And(changed) + "."
	}
	if kept != "" {
		if caller.Here {
			backupPath = kept
			said += " The previous settings file was copied to " + kept + "."
		} else {
			said += " The previous settings file was backed up on the server."
		}
	}
	if len(errs) == 0 {
		if _, _, markErr := s.Mark(ctx, cfg, caller, MarkGone, Blanked); markErr != nil {
			errs = append(errs, markErr)
		}
	}
	return said, backupPath, errors.Join(errs...)
}

// Unset returns required setup steps that are not yet configured for cfg.
func (s *Setup) Unset(ctx context.Context, cfg *config.Config, caller Caller) []firstrun.Step {
	return s.Plan(ctx, cfg, caller).Needs
}

// Follow ends the background work of s with ctx, the server lifetime, and watches settings changes so cached first-run answers stay
// current.
func (s *Setup) Follow(ctx context.Context) {
	context.AfterFunc(ctx, s.end)
	s.dues.follow(ctx, s.config, func() { s.changed(Change{}) })
}

// Unattended starts the server-lifetime setup work at server startup: it follows settings so cached first-run answers stay current,
// works out the launch profile's answer before anything asks for it, then lets each registrant attend every profile and logs missing
// setup requirements, all in the background.
func (s *Setup) Unattended(ctx context.Context) {
	s.Follow(ctx)
	finish := s.dues.begin()
	if !s.spawn(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Msg("Failed to check unconfigured setup steps")
			}
		}()
		finish(func() { s.answer(ctx, s.config, Caller{Here: true}) })
		entries, err := os.ReadDir(filepath.Dir(s.config.ProfileDir("default")))
		if err != nil {
			log.Warn().Err(err).Msg("Failed to list profiles to check setup status")
			return
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if entry.IsDir() && config.Named(entry.Name()) {
				cfg := s.config.In(entry.Name())
				s.attend(ctx, cfg)
				s.unattended(ctx, cfg)
			}
		}
	}) {
		// Nothing works the answer out on a setup that closed, so nothing waits for it.
		finish(func() {})
	}
}

// attend gives every Attender registrant, nested registries included, its startup turn for cfg.
func (s *Setup) attend(ctx context.Context, cfg *config.Config) {
	s.Registry.Attend(ctx, cfg)
}

// Attend gives every Attender registrant its startup turn for cfg, isolating each from the others' failures.
func (r *Registry) Attend(ctx context.Context, cfg *config.Config) {
	for _, registrant := range r.registrants {
		attender, ok := registrant.(Attender)
		if !ok {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Error().Any("panic", r).Str("profile", cfg.Profile()).Msg("Setup startup work panicked")
				}
			}()
			attender.Attend(ctx, cfg)
		}()
	}
}

// unattended logs missing required steps for a single profile if any exist.
func (s *Setup) unattended(ctx context.Context, cfg *config.Config) {
	var named []string
	for _, step := range s.Unset(ctx, cfg, Caller{Here: true}) {
		line := step.Title
		if step.Found.Said != "" {
			line += ": " + strings.TrimSuffix(step.Found.Said, ".")
		}
		named = append(named, line)
	}
	if len(named) == 0 {
		return
	}
	log.Warn().Str("profile", cfg.Profile()).Strs("steps", named).Msg("icebath setup is incomplete for this profile, so it cannot reply yet. " +
		"Run /setup from an icebath client to take the missing steps, and /doctor to see what is missing.")
}

// diskAccess provides the built-in step that checks macOS Full Disk Access, which spares a permission prompt for every protected folder.
type diskAccess struct{}

func (d diskAccess) Steps(*config.Config) []Step {
	return []Step{{Step: firstrun.Step{ID: "disk-access", Title: "Folder access", Order: 65, Slash: "/doctor",
		Ways:  []string{firstrun.Quick},
		Scope: firstrun.ScopeHost,
		About: "On macOS, one Full Disk Access grant lets the agent open protected folders without a prompt for each one."},
		Look: d.look}}
}

// blankSlate provides the built-in blank-slate setup step.
type blankSlate struct {
	setup *Setup
}

func (b blankSlate) Steps(*config.Config) []Step {
	return []Step{{Step: firstrun.Step{ID: Blanked, Title: "Blank slate", Order: 95, Ways: []string{firstrun.Blank},
		About: "Disables optional features so you only enable what you want. Each feature can be turned on again in its own settings."},
		Look: b.look}}
}

// look checks whether all blank-slate settings already match their disabled values.
func (b blankSlate) look(_ context.Context, cfg *config.Config, _ Caller) firstrun.Found {
	blanks := b.setup.Blanks(cfg)
	if len(blanks) == 0 {
		return firstrun.Found{Absent: true}
	}
	var left []string
	for _, blank := range blanks {
		if !blank.Held(cfg) {
			left = append(left, blank.Title)
		}
	}
	if len(left) == 0 {
		return firstrun.Found{Done: true, Said: "All optional features are already disabled."}
	}
	return firstrun.Found{Said: strs.Capital(strs.And(left)) + " will be disabled.", Offers: left}
}
