package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Steps a run may take, in their order
var Steps = append(slices.Clone(recipes.Phases), "start")

// What a run says it does while a step runs, by the step
var steps = map[string]string{"bootstrap": "Setting up", "build": "Building", "test": "Testing", "start": "Starting the app"}

// Whether the name is one of the steps a run may take
func IsStep(name string) bool { return slices.Contains(Steps, name) }

// What a run of verify is asked to do
type Options struct {
	// Only works out the recipe, saving it when Save says so, running nothing
	DetectOnly, Save, SkipStart bool
	// Steps to run, every one when empty
	Phases []string
	// Port the started app is asked on in place of the one the recipe names, 0 for that one
	Port int
	// Longest one command of a step may take, and the longest wait for the started app to answer
	Timeout, ReadyTimeout time.Duration
	// Told what the run does now, such as the command a step runs; nil to tell nothing
	Doing func(text string)
	// Asked of every command the run is to start before the first of them starts: why it may not run, nil when it may. nil lets every
	// one run, as for a person who asked for the run themselves
	Allow func(command string) error
	// Why the recipe may not be saved at the path, empty when it may; nil lets it be saved anywhere
	Unwritable func(path string) string
}

// Options of a run of every step with the usual time limits
func Defaults() Options {
	return Options{Timeout: time.Duration(recipes.PhaseTimeout * float64(time.Second)),
		ReadyTimeout: time.Duration(recipes.ReadyTimeout * float64(time.Second))}
}

// What a run reaches: the profile's settings, the ledger it records into, the terminal its steps run on, and the session it is for
type Env struct {
	Config   *config.Config
	Ledger   *Ledger
	Terminal *terminal.Terminal
	Session  string
}

// What a run found: the folder of the project, its recipe and where that came from, the file it was saved to, and how each step went,
// none for a run that only worked out the recipe
type Report struct {
	Root     string
	Recipe   *recipes.Recipe
	Manifest bool
	Saved    string
	Result   *recipes.Result
}

// Whether every step passed and the app, when it was started, answered; a run that only worked out the recipe passes
func (r *Report) OK() bool { return r.Result == nil || r.Result.OK() }

// A name given to a run for a step that is none of those it may take, said to whoever named it
type NotStepError struct{ Name string }

func (e *NotStepError) Error() string {
	return "“" + e.Name + "” is not a step. Choose bootstrap, build, test or start."
}

// A path given to a run that is no folder
type NotFolderError struct{ Path string }

func (e *NotFolderError) Error() string { return e.Path + " is not a folder." }

// A folder that holds no project verify recognizes
type NoRecipeError struct{ Root string }

func (e *NoRecipeError) Error() string {
	return e.Root + " holds no project that icebath recognizes. Write a recipe of your own in " + recipes.ManifestPath(e.Root) + "."
}

// Works out the recipe of the project in the folder, or reads its saved one, saving it when asked, then runs its steps and records the run
// as evidence for the project's workspace
func Run(ctx context.Context, env Env, path string, o Options) (*Report, error) {
	for _, phase := range o.Phases {
		if !IsStep(phase) {
			return nil, &NotStepError{Name: phase}
		}
	}
	root := fsx.Resolved(path)
	if !fsx.IsDir(root) {
		return nil, &NotFolderError{Path: root}
	}
	doing := func(text string) {
		if o.Doing != nil {
			o.Doing(text)
		}
	}
	doing("Reading the recipe")
	recipe, source, err := recipes.LoadOrDetect(root)
	if err != nil {
		return nil, errors.New("Could not read the recipe of the project. " + strs.Full(err.Error()))
	}
	if recipe == nil {
		return nil, &NoRecipeError{Root: root}
	}
	report := &Report{Root: root, Recipe: recipe, Manifest: source == "manifest"}
	if !report.Manifest {
		merge(root, recipe)
	}
	if o.Port != 0 {
		recipe.Port = o.Port
	}
	if o.Save {
		if o.Unwritable != nil {
			if refusal := o.Unwritable(recipes.ManifestPath(root)); refusal != "" {
				return nil, errors.New("Could not save the recipe. " + strs.Full(refusal))
			}
		}
		saved, err := recipes.SaveManifest(root, recipe)
		if err != nil {
			return nil, errors.New("Could not save the recipe. " + strs.Full(err.Error()))
		}
		report.Saved = saved
	}
	if o.DetectOnly {
		return report, nil
	}
	if o.Allow != nil {
		for _, command := range planned(recipe, o) {
			if err := o.Allow(command); err != nil {
				return nil, err
			}
		}
	}
	run := recipes.Defaults()
	run.Phases, run.SkipStart, run.Port = o.Phases, o.SkipStart, o.Port
	run.PhaseTimeout, run.ReadyTimeout = cmp.Or(o.Timeout, run.PhaseTimeout), cmp.Or(o.ReadyTimeout, run.ReadyTimeout)
	run.Supervisor, run.Config = env.Terminal.Supervisor, env.Config
	// The steps run on this machine with the profile's own environment, a session's with the toolchain of its client
	if env.Session == "" {
		run.Env = env.Terminal.ChildEnv(env.Config, nil)
	} else {
		run.Env = env.Terminal.SessionEnv(env.Config, env.Session)
	}
	run.Doing = func(phase, command string) { doing(cmp.Or(steps[phase], phase) + " with " + command) }
	result, err := recipes.Run(ctx, root, recipe, run)
	if err != nil {
		return nil, errors.New("Could not run the recipe. " + strs.Full(err.Error()))
	}
	result.Source = source
	report.Result = result
	record(ctx, env, root, recipe, result, len(o.Phases) > 0 || o.SkipStart)
	return report, nil
}

// Commands a run of the recipe may start, in their order: those of the steps chosen, then the one that starts the app
func planned(recipe *recipes.Recipe, o Options) []string {
	chosen := func(step string) bool { return len(o.Phases) == 0 || slices.Contains(o.Phases, step) }
	var out []string
	for _, step := range []struct {
		name     string
		commands []string
	}{{"bootstrap", recipe.Bootstrap}, {"build", recipe.Build}, {"test", recipe.Test}} {
		if chosen(step.name) {
			out = append(out, step.commands...)
		}
	}
	if !o.SkipStart && chosen("start") && recipe.Start != "" {
		out = append(out, recipe.Start)
	}
	return out
}

// Adds the checks the project's files name to the test phase of a detected recipe, a saved manifest being left as it is
func merge(root string, recipe *recipes.Recipe) {
	project := tools.ProjectAt(root)
	var existing []string
	for _, command := range slices.Concat(recipe.Bootstrap, recipe.Build, recipe.Test) {
		existing = append(existing, strings.TrimSpace(command))
	}
	for _, command := range project.Verify {
		if command = strings.TrimSpace(command); command != "" && !slices.Contains(existing, command) {
			recipe.Test = append(recipe.Test, command)
			existing = append(existing, command)
		}
	}
}

// Records the run as evidence for the project's workspace, a partial one as targeted; a ledger that fails leaves the run as it is
func record(ctx context.Context, env Env, root string, recipe *recipes.Recipe, result *recipes.Result, partial bool) {
	var tails []string
	for _, p := range result.Phases {
		if p.Tail != "" {
			tails = append(tails, fmt.Sprintf("[%s] %s\n%s", p.Phase, p.Command, p.Tail))
		}
	}
	if r := result.Readiness; r != nil {
		answer := "not ready (" + cmp.Or(r.Error, "timeout") + ")"
		if r.Ready {
			answer = fmt.Sprintf("ready (HTTP %d)", *r.Status)
		}
		tails = append(tails, fmt.Sprintf("[start] %s -> %s", cmp.Or(recipe.Start, "(none)"), answer))
	}
	scope := "full"
	if partial {
		scope = "targeted"
	}
	env.Ledger.Verify(ctx, env.Config, root, env.Session, result.OK(), scope, strings.Join(tails, "\n"))
}

// Word a person reads a step as, such as Setup for bootstrap
func Word(step string) string {
	switch step {
	case "bootstrap":
		return "Setup"
	case "build", "test", "start":
		return strs.Capital(step)
	}
	return step
}

// How a step went, as a person reads it
func Outcome(ok, timedOut bool) string {
	switch {
	case ok:
		return "Passed"
	case timedOut:
		return "Timed out"
	}
	return "Failed"
}

// Where a recipe came from, in words
func Source(manifest bool) string {
	if manifest {
		return "read from .icebath/environment.json"
	}
	return "worked out from the files of the project"
}

// What a recipe is of, the folder of its project when one is given, and where it came from, in words, such as Go project in ~/code/app,
// worked out from the files of the project
func Described(name, root string, manifest bool) string {
	what := strs.Capital(strs.Filled(name, "A project"))
	if root != "" {
		what += " in " + fsx.Tilde(root)
	}
	return what + ", " + Source(manifest)
}

// Length of a step given in seconds as words, to a tenth of a second
func Took(seconds float64) string {
	return strs.Span(time.Duration(seconds * float64(time.Second)).Round(100 * time.Millisecond))
}

// Whether the started app answered at the address, in a sentence: the status it answered with, else the last failure to reach it
func Answered(url string, ready bool, status int32, failure string) string {
	switch {
	case ready:
		return fmt.Sprintf("The app answered at %s with HTTP status %d.", url, status)
	case failure != "":
		return fmt.Sprintf("The app did not answer at %s: %s.", url, strings.TrimSuffix(failure, "."))
	}
	return fmt.Sprintf("The app did not answer at %s in time.", url)
}
