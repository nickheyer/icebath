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

	"github.com/nickheyer/icebath/v2/internal/config"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Step represents a single first-run setup step provided by a feature.
type Step struct {
	firstrun.Step
	// Look inspects local machine and profile state without making network calls. Nil if no check applies.
	Look func(ctx context.Context, cfg *config.Config) firstrun.Found
	// Prove tests the step on user request (for example, sending a short prompt to the selected model). Nil if untested.
	Prove func(ctx context.Context, cfg *config.Config) (Proof, error)
}

// Proof is the outcome of running a step's Prove check.
type Proof struct {
	Worked bool
	// Said summarizes what the check observed for display to the user.
	Said string
}

type Registrant interface {
	// Steps returns setup steps for cfg quickly, while slow checks belong in Step.Look.
	Steps(cfg *config.Config) []Step
}

// Steps is a static slice Registrant.
type Steps []Step

func (s Steps) Steps(*config.Config) []Step { return s }

// Blank describes a single feature disabled by the blank-slate step: a setting, or another change such as a marker file.
type Blank struct {
	// Key is the setting key and To is the value written by blank-slate setup. Key is empty when Apply makes the change.
	Key string
	To  any
	// Title is the feature label and Said describes its disabled state.
	Title, Said string
	// Apply disables a feature that is not a single setting, and Holds reports whether it is already disabled. Both are nil for a setting.
	Apply func(cfg *config.Config) error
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

type Registry struct {
	registrants []Registrant
	// host points to the owning Setup instance when nested, or nil on the root Setup.
	host *Setup
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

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

func (r *Registry) Host() *Setup {
	return r.host
}

type Setup struct {
	Registry
	config *config.Config
	// mu serializes reads and writes to setup progress files.
	mu sync.Mutex
	// looking shares overlapping step inspections per profile, and proving shares verification checks per profile and step.
	looking flight[[]firstrun.Step]
	proving flight[Proof]
	// dues caches each profile's first-run answer between changes.
	dues dues
	// lmu guards listeners, which are told when a profile's first-run state may have moved.
	lmu       sync.Mutex
	listeners map[*listener]struct{}
	// dmu guards life, the server lifetime that bounds background work, and desktop, the local desktop connection record.
	dmu     sync.Mutex
	life    context.Context
	desktop desktop
}

func New(cfg *config.Config) *Setup {
	setupconfig.Register(cfg)
	s := &Setup{config: cfg}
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

// Look inspects all registered setup steps concurrently within lookWait per step. Overlapping calls for one profile share one
// inspection, and a caller whose ctx ends first gets no steps.
func (s *Setup) Look(ctx context.Context, cfg *config.Config) []firstrun.Step {
	steps, err := s.looking.do(ctx, s.lifetime(), cfg.Profile(), func(ctx context.Context) ([]firstrun.Step, error) {
		return s.inspect(ctx, cfg), nil
	})
	if err != nil {
		return nil
	}
	return slices.Clone(steps)
}

// inspect runs every step's Look concurrently.
func (s *Setup) inspect(ctx context.Context, cfg *config.Config) []firstrun.Step {
	steps := s.Steps(cfg)
	out := make([]firstrun.Step, len(steps))
	var group sync.WaitGroup
	for i, step := range steps {
		out[i] = step.Step
		out[i].Proves = out[i].Proves || step.Prove != nil
		if step.Look == nil {
			continue
		}
		group.Go(func() {
			out[i].Found = look(ctx, cfg, step)
		})
	}
	group.Wait()
	return out
}

// look executes step.Look with timeout and panic recovery.
func look(ctx context.Context, cfg *config.Config, step Step) (found firstrun.Found) {
	ctx, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	done := make(chan firstrun.Found, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Str("step", step.ID).Msg("Setup step check panicked")
				done <- firstrun.Found{Said: "Unable to inspect this step."}
			}
		}()
		done <- step.Look(ctx, cfg)
	}()
	select {
	case found = <-done:
		return found
	case <-ctx.Done():
		return firstrun.Found{Said: "This check timed out, so its status is unknown."}
	}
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

// Standing inspects all steps and loads setup progress, falling back to empty progress if unreadable.
func (s *Setup) Standing(ctx context.Context, cfg *config.Config) ([]firstrun.Step, firstrun.Progress) {
	progress, err := s.Progress(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	return s.Look(ctx, cfg), progress
}

// Plan builds the first-run plan from current step inspection and saved progress.
func (s *Setup) Plan(ctx context.Context, cfg *config.Config) firstrun.Plan {
	return firstrun.Make(s.Standing(ctx, cfg))
}

// Setup progress marks recorded for user actions.
const (
	// MarkView records that a step was opened.
	MarkView = "view"
	MarkSkip = "skip"
	// MarkUnskip restores a skipped step.
	MarkUnskip = "unskip"
	// MarkGone records that a step page was visited.
	MarkGone = "gone"
	// MarkWay records the chosen setup mode.
	MarkWay = "way"
	// MarkFinish completes setup so it no longer opens automatically.
	MarkFinish = "finish"
	// MarkAgain resets setup progress.
	MarkAgain = "again"
	// MarkOffered records that the personalization offer was shown, so it is not offered again.
	MarkOffered = "offered"
	// MarkReset backs up the profile settings file, restores default settings, and restarts setup.
	MarkReset = "reset"
)

// Mark records a user setup action and returns the updated steps and progress.
func (s *Setup) Mark(ctx context.Context, cfg *config.Config, mark, about string) ([]firstrun.Step, firstrun.Progress, error) {
	about = strings.TrimSpace(about)
	switch mark {
	case MarkView, MarkSkip, MarkUnskip, MarkGone:
		// Accept any valid step ID since client-local steps are not in the profile registry.
		if about == "" || strings.ContainsAny(about, " \t\n/") {
			return nil, firstrun.Progress{}, fmt.Errorf("Setup step %q does not exist.", about)
		}
	case MarkWay:
		if !firstrun.Way(about) {
			return nil, firstrun.Progress{}, fmt.Errorf("Setup mode %q is invalid. Available modes: %s.", about,
				strs.And(firstrun.Ways))
		}
	case MarkFinish, MarkAgain:
	case MarkOffered:
		if err := offered(cfg); err != nil {
			return nil, firstrun.Progress{}, err
		}
		steps, progress := s.Standing(ctx, cfg)
		return steps, progress, nil
	case MarkReset:
		if _, err := s.Reset(ctx, cfg); err != nil {
			return nil, firstrun.Progress{}, err
		}
		steps, progress := s.Standing(ctx, cfg)
		return steps, progress, nil
	default:
		return nil, firstrun.Progress{}, fmt.Errorf("Unknown setup action %q.", mark)
	}
	steps := s.Look(ctx, cfg)
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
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
	err = write(cfg, progress)
	s.mu.Unlock()
	if err == nil && mark == MarkFinish {
		markUsed()
	}
	change := Change{Profile: cfg.Profile()}
	switch {
	case err != nil:
	case mark == MarkFinish && open:
		change.Ended = EndFinished
	case mark == MarkAgain && open:
		change.Ended = EndReplaced
	}
	s.changed(change)
	return steps, progress, err
}

// offered records the personalization offer as shown in the profile's shown tips.
func offered(cfg *config.Config) error {
	seen := cfg.GetStringSlice(setupconfig.Seen)
	if slices.Contains(seen, setupconfig.TipProfile) {
		return nil
	}
	if err := cfg.Change(setupconfig.Seen, append(slices.Clone(seen), setupconfig.TipProfile)); err != nil {
		return fmt.Errorf("Failed to record the personalization offer: %w", err)
	}
	return nil
}

// Reset copies the profile settings file next to itself, rewrites it with default settings, and restarts setup. The copy is written
// before the reset, so a value the user customized can be restored from it.
func (s *Setup) Reset(ctx context.Context, cfg *config.Config) (string, error) {
	_, own := cfg.Files()
	if own == "" {
		return "", errors.New("Remote Config manages settings for this profile, so they cannot be reset here.")
	}
	kept, err := keep(own)
	if err != nil {
		return "", err
	}
	said := "Settings were already at their defaults."
	if kept != "" {
		if _, err := cfg.Rewrite(false, nil, false); err != nil {
			return "", fmt.Errorf("Failed to reset settings to defaults: %w", err)
		}
		said = "Settings were reset to defaults. The previous settings file was copied to " + kept + "."
	}
	if _, _, err := s.Mark(ctx, cfg, MarkAgain, ""); err != nil {
		return said, err
	}
	return said, nil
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
func (s *Setup) Prove(ctx context.Context, cfg *config.Config, id string) (Proof, error) {
	step, ok := s.Step(cfg, id)
	if !ok {
		return Proof{}, fmt.Errorf("Setup step %q does not exist in this profile.", id)
	}
	if step.Prove == nil {
		return Proof{}, fmt.Errorf("%s has no verification check.", step.Title)
	}
	return s.proving.do(ctx, s.lifetime(), cfg.Profile()+"\x00"+id, func(ctx context.Context) (Proof, error) {
		return s.prove(ctx, cfg, step)
	})
}

// prove runs step's check within proveWait and records whether it worked.
func (s *Setup) prove(ctx context.Context, cfg *config.Config, step Step) (Proof, error) {
	id := step.ID
	tried, cancel := context.WithTimeout(ctx, proveWait)
	defer cancel()
	proof, err := step.Prove(tried, cfg)
	if err != nil {
		proof = Proof{Said: strs.Full(err.Error())}
	}
	if errors.Is(tried.Err(), context.DeadlineExceeded) && !proof.Worked {
		proof.Said = strings.TrimSpace(proof.Said + " Check timed out after " + proveWait.String() + ".")
	}
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	progress.Prove(id, proof.Worked, time.Now().UTC())
	err = write(cfg, progress)
	s.mu.Unlock()
	s.changed(Change{Profile: cfg.Profile()})
	return proof, err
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
func (s *Setup) Blankout(ctx context.Context, cfg *config.Config) (string, error) {
	blanks := slices.DeleteFunc(s.Blanks(cfg), func(blank Blank) bool { return blank.Held(cfg) })
	// Setup copies the settings file before it changes settings, so a value the user customized can be restored.
	kept := ""
	if _, own := cfg.Files(); own != "" && slices.ContainsFunc(blanks, func(blank Blank) bool { return blank.Apply == nil }) {
		var err error
		if kept, err = keep(own); err != nil {
			return "", err
		}
	}
	var changed []string
	var errs []error
	for _, blank := range blanks {
		if blank.Apply != nil {
			if err := blank.Apply(cfg); err != nil {
				errs = append(errs, fmt.Errorf("%s could not be changed: %w", blank.Title, err))
				continue
			}
		} else if err := cfg.Change(blank.Key, blank.To); err != nil {
			errs = append(errs, fmt.Errorf("%s could not be changed: %w", blank.Title, err))
			continue
		}
		changed = append(changed, blank.Title+" "+blank.Said)
	}
	said := "Nothing left to disable."
	if len(changed) > 0 {
		said = "Disabled optional features: " + strs.And(changed) + "."
	}
	if kept != "" {
		said += " The previous settings file was copied to " + kept + "."
	}
	if len(errs) == 0 {
		if _, _, err := s.Mark(ctx, cfg, MarkGone, Blanked); err != nil {
			errs = append(errs, err)
		}
	}
	return said, errors.Join(errs...)
}

// Unset returns required setup steps that are not yet configured for cfg.
func (s *Setup) Unset(ctx context.Context, cfg *config.Config) []firstrun.Step {
	return s.Plan(ctx, cfg).Needs
}

// Unattended starts the server-lifetime setup work at server startup: it follows settings so cached first-run answers stay current,
// works out the launch profile's answer before anything asks for it, then lets each registrant attend every profile and logs missing
// setup requirements, all in the background.
func (s *Setup) Unattended(ctx context.Context) {
	s.dmu.Lock()
	s.life = ctx
	s.dmu.Unlock()
	s.dues.follow(ctx, s.config, func() { s.changed(Change{}) })
	finish := s.dues.begin()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Msg("Failed to check unconfigured setup steps")
			}
		}()
		finish(func() { s.answer(ctx, s.config) })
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
	}()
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

// lifetime returns the server lifetime context, or a background context before the server started.
func (s *Setup) lifetime() context.Context {
	s.dmu.Lock()
	defer s.dmu.Unlock()
	if s.life == nil {
		return context.Background()
	}
	return s.life
}

// unattended logs missing required steps for a single profile if any exist.
func (s *Setup) unattended(ctx context.Context, cfg *config.Config) {
	var named []string
	for _, step := range s.Unset(ctx, cfg) {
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
		"Run /setup in a terminal or configure settings; run /doctor to see what is missing.")
}

// diskAccess provides the built-in step that checks macOS Full Disk Access, which spares a permission prompt for every protected folder.
type diskAccess struct{}

func (d diskAccess) Steps(*config.Config) []Step {
	return []Step{{Step: firstrun.Step{ID: "disk-access", Title: "Folder access", Order: 65, Slash: "/doctor", Ways: []string{firstrun.Quick},
		About: "On macOS, one Full Disk Access grant lets the agent open protected folders without a prompt for each one."},
		Look: d.look}}
}

// blankSlate provides the built-in blank-slate setup step.
type blankSlate struct {
	setup *Setup
}

func (b blankSlate) Steps(*config.Config) []Step {
	return []Step{{Step: firstrun.Step{ID: Blanked, Title: "Blank slate", Order: 95, Ways: []string{firstrun.Blank},
		About: "Disables optional features so you only enable what you want. Each feature can be re-enabled on its own settings page."},
		Look: b.look}}
}

// look checks whether all blank-slate settings already match their disabled values.
func (b blankSlate) look(_ context.Context, cfg *config.Config) firstrun.Found {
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
