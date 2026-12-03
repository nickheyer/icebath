// Package setup is the first run of icebath: the steps of setting it up that the features offer, what this computer and profile have of
// each, read without sending anything anywhere, and the progress the person made, kept for the profile so a first run interrupted comes
// back where it was and one finished never comes back by itself. A step that proves itself is tried once the person asks, and the blank
// slate turns off what each feature says is not the basics. The host names no feature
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

// File of a profile's folder the progress of its first run is kept in
const File = "setup.json"

// Id of the host's own step, the blank slate, whose page the setup screen shows itself
const Blanked = "blank"

// Longest the look of one step may take, and a try of one
const (
	lookWait  = 5 * time.Second
	proveWait = 90 * time.Second
)

// One step of setting icebath up, as a feature offers it
type Step struct {
	firstrun.Step
	// Reads what this computer and the profile have of the step, sending nothing anywhere; nil for a step that finds nothing
	Look func(ctx context.Context, cfg *config.Config) firstrun.Found
	// Tries the step once the person asks, such as the model of new sessions asked for one word; nil for a step with no try
	Prove func(ctx context.Context, cfg *config.Config) (Proof, error)
}

// What a try of a step came to
type Proof struct {
	Worked bool
	// What the try found, a sentence or two a person reads, such as how long the model took to answer and what the try cost
	Said string
}

type Registrant interface {
	// Steps the feature offers the profile of the settings, read quickly: what is slow goes in Look
	Steps(cfg *config.Config) []Step
}

// A registrant whose steps are fixed once registered
type Steps []Step

func (s Steps) Steps(*config.Config) []Step { return s }

// One thing the blank slate turns off, as the feature that owns it says
type Blank struct {
	// Setting it writes, and the value it writes there
	Key string
	To  any
	// What it is, as the plan of the blank slate lists it, such as Memory; and what becomes of it, a phrase such as off
	Title, Said string
}

// A registrant whose feature has something the blank slate turns off
type Blanker interface {
	Blank(cfg *config.Config) []Blank
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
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

// What every registrant's feature has the blank slate turn off, a registry nested in the host among them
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
	// Held while the progress of a profile is read and written
	mu sync.Mutex
}

func New(cfg *config.Config) *Setup {
	setupconfig.Register(cfg)
	s := &Setup{config: cfg}
	s.Registry.Register(blankSlate{setup: s})
	return s
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (s *Setup) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Every step the features offer the profile of the settings, each with what this computer and the profile have of it, looked at all at
// once and each within a few seconds; a look that runs over or fails says so in the step's words
func (s *Setup) Look(ctx context.Context, cfg *config.Config) []firstrun.Step {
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

// What a step's look found, within its time; a look that panics or runs over says it could not look
func look(ctx context.Context, cfg *config.Config, step Step) (found firstrun.Found) {
	ctx, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	done := make(chan firstrun.Found, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Str("step", step.ID).Msg("Looking at a step of the first run failed")
				done <- firstrun.Found{Said: "icebath could not look at this here."}
			}
		}()
		done <- step.Look(ctx, cfg)
	}()
	select {
	case found = <-done:
		return found
	case <-ctx.Done():
		return firstrun.Found{Said: "Looking at this took too long, so icebath can't say how it stands."}
	}
}

// Step of the id among those the features offer the profile, false for none
func (s *Setup) Step(cfg *config.Config, id string) (Step, bool) {
	for _, step := range s.Steps(cfg) {
		if step.ID == id {
			return step, true
		}
	}
	return Step{}, false
}

// Path of the file the progress of the profile of the settings is kept in
func path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), File)
}

// What the person did of the first run of the profile of the settings, nothing for a profile that never started one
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
		return progress, fmt.Errorf("The progress of the first run could not be read: %w", err)
	}
	if err := json.Unmarshal(data, &progress); err != nil {
		return firstrun.Progress{}, fmt.Errorf("The progress of the first run in %s does not read, so it starts over: %w", path(cfg), err)
	}
	return progress, nil
}

func write(cfg *config.Config, progress firstrun.Progress) error {
	data, err := json.MarshalIndent(progress, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(path(cfg), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("The progress of the first run could not be kept: %w", err)
	}
	return nil
}

// Every step the features offer the profile of the settings with what was found of it, and what the person did of its first run. A
// progress that does not read is taken as none, the first run starting over
func (s *Setup) Standing(ctx context.Context, cfg *config.Config) ([]firstrun.Step, firstrun.Progress) {
	progress, err := s.Progress(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("The progress of the first run is taken as none")
	}
	return s.Look(ctx, cfg), progress
}

// The plan of the first run of the profile of the settings as it stands: every step with what was found of it and what the person did. A
// progress that does not read is taken as none, the first run starting over
func (s *Setup) Plan(ctx context.Context, cfg *config.Config) firstrun.Plan {
	return firstrun.Make(s.Standing(ctx, cfg))
}

// What a person does in the first run, the step or the way it is about after it
const (
	// The step in view
	MarkView = "view"
	MarkSkip = "skip"
	// A skip taken back
	MarkUnskip = "unskip"
	// The step's page gone through
	MarkGone = "gone"
	// The way chosen, named after it
	MarkWay = "way"
	// The first run ended, never to open by itself again
	MarkFinish = "finish"
	// The first run started over
	MarkAgain = "again"
)

// Records what the person did of the first run of the profile of the settings and gives the steps and the progress as they stand after it.
// The window that shows the first run ends it once nothing waits any more, as it alone knows the steps of its own computer too
func (s *Setup) Mark(ctx context.Context, cfg *config.Config, mark, about string) ([]firstrun.Step, firstrun.Progress, error) {
	about = strings.TrimSpace(about)
	switch mark {
	case MarkView, MarkSkip, MarkUnskip, MarkGone:
		// A step of the window's own computer is one the profile's steps do not hold, so any id a step may have is taken
		if about == "" || strings.ContainsAny(about, " \t\n/") {
			return nil, firstrun.Progress{}, fmt.Errorf("There is no step %q in the first run.", about)
		}
	case MarkWay:
		if !firstrun.Way(about) {
			return nil, firstrun.Progress{}, fmt.Errorf("There is no way %q through the first run. The ways are %s.", about,
				strs.And(firstrun.Ways))
		}
	case MarkFinish, MarkAgain:
	default:
		return nil, firstrun.Progress{}, fmt.Errorf("Nothing in the first run is done by %q.", mark)
	}
	steps := s.Look(ctx, cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("The progress of the first run is taken as none")
	}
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
	return steps, progress, write(cfg, progress)
}

// Tries the step of the id once the person asked, within a minute and a half, and keeps whether it worked: a step said to work is one whose
// try worked since
func (s *Setup) Prove(ctx context.Context, cfg *config.Config, id string) (Proof, error) {
	step, ok := s.Step(cfg, id)
	if !ok {
		return Proof{}, fmt.Errorf("There is no step %q in the first run of this profile.", id)
	}
	if step.Prove == nil {
		return Proof{}, fmt.Errorf("%s has nothing to try.", step.Title)
	}
	tried, cancel := context.WithTimeout(ctx, proveWait)
	defer cancel()
	proof, err := step.Prove(tried, cfg)
	if err != nil {
		proof = Proof{Said: strs.Full(err.Error())}
	}
	if errors.Is(tried.Err(), context.DeadlineExceeded) && !proof.Worked {
		proof.Said = strings.TrimSpace(proof.Said + " The try was given up after " + proveWait.String() + ".")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("The progress of the first run is taken as none")
	}
	progress.Prove(id, proof.Worked, time.Now().UTC())
	return proof, write(cfg, progress)
}

// What the blank slate turns off for the profile of the settings, each feature's part in the order they registered; a setting this build
// leaves out, such as that of a plugin it does not carry, is left out with it
func (s *Setup) Blanks(cfg *config.Config) []Blank {
	var out []Blank
	for _, blank := range s.Blank(cfg) {
		if _, _, known := cfg.Setting(blank.Key); known {
			out = append(out, blank)
		}
	}
	return out
}

// Whether the setting holds the value the blank slate writes, for the profile of the settings
func (b Blank) Held(cfg *config.Config) bool {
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

// Writes the blank slate for the profile of the settings, every setting through its own guard, and records the step gone through: what it
// changed, a sentence, and what it could not, each with why
func (s *Setup) Blankout(ctx context.Context, cfg *config.Config) (string, error) {
	var changed []string
	var errs []error
	for _, blank := range s.Blanks(cfg) {
		if blank.Held(cfg) {
			continue
		}
		if err := cfg.Change(blank.Key, blank.To); err != nil {
			errs = append(errs, fmt.Errorf("%s was left as it is: %w", blank.Title, err))
			continue
		}
		changed = append(changed, blank.Title+" "+blank.Said)
	}
	said := "Nothing was left to turn off."
	if len(changed) > 0 {
		said = "The blank slate is written: " + strs.And(changed) + "."
	}
	if len(errs) == 0 {
		if _, _, err := s.Mark(ctx, cfg, MarkGone, Blanked); err != nil {
			errs = append(errs, err)
		}
	}
	return said, errors.Join(errs...)
}

// Steps icebath needs that the profile of the settings has not set up, in their order
func (s *Setup) Unset(ctx context.Context, cfg *config.Config) []firstrun.Step {
	return s.Plan(ctx, cfg).Needs
}

// Logs what each profile still needs to set up, as a server starts with nobody watching; runs in the background since it can take a few
// seconds
func (s *Setup) Unattended(ctx context.Context) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Msg("Looking at what is not set up failed")
			}
		}()
		entries, err := os.ReadDir(filepath.Dir(s.config.ProfileDir("default")))
		if err != nil {
			log.Warn().Err(err).Msg("The profiles could not be listed to say what they have not set up")
			return
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if entry.IsDir() && config.Named(entry.Name()) {
				s.unattended(ctx, s.config.In(entry.Name()))
			}
		}
	}()
}

// Logs what the profile still needs to set up, nothing when it needs nothing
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
	log.Warn().Str("profile", cfg.Profile()).Strs("steps", named).Msg("icebath is not set up yet for the profile, so no reply can be " +
		"made on it. Open icebath in a terminal and type /setup, or set it up in the settings; /doctor says what is missing.")
}

// The host's own step: the blank slate, which turns off all but the basics as every feature says its part of them, so what it turns off is
// said by what was found of it, never by the host
type blankSlate struct {
	setup *Setup
}

func (b blankSlate) Steps(*config.Config) []Step {
	return []Step{{Step: firstrun.Step{ID: Blanked, Title: "Blank slate", Order: 95, Ways: []string{firstrun.Blank},
		About: "Turns off all but the basics, each feature saying what of it is more, so you turn on only what you want. Each comes back " +
			"on in its own page."}, Look: b.look}}
}

// Whether every setting the blank slate writes holds its value already; a profile where nothing would change has nothing to do here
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
		return firstrun.Found{Done: true, Said: "Everything the blank slate turns off is off."}
	}
	return firstrun.Found{Said: strs.Capital(strs.And(left)) + " would be turned off.", Offers: left}
}
