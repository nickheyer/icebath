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

// Steps returns all verification phases in execution order: the recipe phases, then starting the app.
func Steps() []string { return slices.Concat(recipes.Phases, []string{"start"}) }

// progress returns the progress label shown while a verification step runs.
func progress(step string) string {
	switch step {
	case "bootstrap":
		return "Setting up"
	case "build":
		return "Building"
	case "test":
		return "Testing"
	case "start":
		return "Starting the app"
	}
	return step
}

// IsStep reports whether name is a valid verification step.
func IsStep(name string) bool { return name == "start" || slices.Contains(recipes.Phases, name) }

// Options configures a verify run.
type Options struct {
	// DetectOnly detects and optionally saves the recipe without executing it.
	DetectOnly, Save, SkipStart bool
	// Phases restricts execution to the named steps (all steps when empty).
	Phases []string
	// Port overrides the recipe's readiness probe port when nonzero.
	Port int
	// Timeout and ReadyTimeout set per-command and app readiness time limits.
	Timeout, ReadyTimeout time.Duration
	// Doing receives progress updates as steps run (ignored if nil).
	Doing func(text string)
	// Allow validates each planned command before execution starts (nil allows all commands).
	Allow func(command string) error
	// Unwritable returns an error message if the manifest path cannot be written (nil allows all paths).
	Unwritable func(path string) string
	// Approve requests interactive user approval to write the manifest path, returning an error if denied (nil skips prompting for local UI runs).
	Approve func(path string) error
	// Start is invoked once all planned commands are approved, right before saving or executing the recipe (ignored if nil).
	Start func()
}

// Defaults returns standard verify Options with default timeouts.
func Defaults() Options {
	return Options{Timeout: time.Duration(recipes.PhaseTimeout * float64(time.Second)),
		ReadyTimeout: time.Duration(recipes.ReadyTimeout * float64(time.Second))}
}

// Env holds dependencies for a verify run.
type Env struct {
	Config   *config.Config
	Ledger   *Ledger
	Terminal *terminal.Terminal
	Session  string
}

// Report describes the resolved recipe, optional saved path, and execution result of a verify run.
type Report struct {
	Root     string
	Recipe   *recipes.Recipe
	Manifest bool
	Saved    string
	Result   *recipes.Result
}

// OK reports whether all executed steps passed (true for detect-only runs).
func (r *Report) OK() bool { return r.Result == nil || r.Result.OK() }

// NotStepError indicates an invalid verification step name.
type NotStepError struct{ Name string }

func (e *NotStepError) Error() string {
	return "“" + e.Name + "” is not a step. Choose bootstrap, build, test or start."
}

// NotFolderError indicates the target path is not a folder.
type NotFolderError struct{ Path string }

func (e *NotFolderError) Error() string { return e.Path + " is not a folder." }

// NoRecipeError indicates no supported project type or manifest was found at Root.
type NoRecipeError struct{ Root string }

func (e *NoRecipeError) Error() string {
	return e.Root + " is not a project type that icebath recognizes. Write your own recipe in " + recipes.ManifestPath(e.Root) + "."
}

// Run loads or detects a project's verification recipe, optionally saves and executes it, and records evidence in the ledger.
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
		return nil, errors.New("Could not read the project's recipe. " + strs.Full(err.Error()))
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
	// Reject unwritable recipe paths before prompting for command approvals so the user is never prompted for a failing run.
	if o.Save && o.Unwritable != nil {
		if refusal := o.Unwritable(recipes.ManifestPath(root)); refusal != "" {
			return nil, errors.New("Could not save the recipe. " + strs.Full(refusal))
		}
	}
	if o.Save && o.Approve != nil {
		if err := o.Approve(recipes.ManifestPath(root)); err != nil {
			return nil, err
		}
	}
	// Every planned command is allowed before anything changes, so a run the user refuses saves nothing either.
	if o.Allow != nil && !o.DetectOnly {
		for _, command := range planned(recipe, o) {
			if err := o.Allow(command); err != nil {
				return nil, err
			}
		}
	}
	// A run that only reads the recipe changes nothing, so it never starts.
	if o.Start != nil && (o.Save || !o.DetectOnly) {
		o.Start()
	}
	if o.Save {
		saved, err := recipes.SaveManifest(root, recipe)
		if err != nil {
			return nil, errors.New("Could not save the recipe. " + strs.Full(err.Error()))
		}
		report.Saved = saved
	}
	if o.DetectOnly {
		return report, nil
	}
	run := recipes.Defaults()
	run.Phases, run.SkipStart, run.Port = o.Phases, o.SkipStart, o.Port
	run.PhaseTimeout, run.ReadyTimeout = cmp.Or(o.Timeout, run.PhaseTimeout), cmp.Or(o.ReadyTimeout, run.ReadyTimeout)
	run.Supervisor, run.Config = env.Terminal.Supervisor, env.Config
	// Use the session's client environment when available, otherwise the profile's child environment.
	if env.Session == "" {
		run.Env = env.Terminal.ChildEnv(env.Config, nil)
	} else {
		run.Env = env.Terminal.SessionEnv(env.Config, env.Session)
	}
	run.Doing = func(phase, command string) { doing(progress(phase) + " with " + command) }
	result, err := recipes.Run(ctx, root, recipe, run)
	if err != nil {
		return nil, errors.New("Could not run the recipe. " + strs.Full(err.Error()))
	}
	result.Source = source
	report.Result = result
	record(ctx, env, root, recipe, result, len(o.Phases) > 0 || o.SkipStart)
	return report, nil
}

// planned returns the ordered list of commands that Run will execute.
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

// merge appends project-detected verification commands to an auto-detected recipe's test phase.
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

// record writes the verify run outcome to the ledger, ignoring ledger errors.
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

// Word returns the user-facing label for a verification step.
func Word(step string) string {
	switch step {
	case "bootstrap":
		return "Setup"
	case "build", "test", "start":
		return strs.Capital(step)
	}
	return step
}

// Outcome returns the user-facing status label for a verification step.
func Outcome(ok, timedOut bool) string {
	switch {
	case ok:
		return "Passed"
	case timedOut:
		return "Timed out"
	}
	return "Failed"
}

// Source returns a description of whether the recipe came from a manifest or project files.
func Source(manifest bool) string {
	if manifest {
		return "read from .icebath/environment.json"
	}
	return "detected from the project's files"
}

// Described formats a project summary combining its name, path, and recipe source.
func Described(name, root string, manifest bool) string {
	what := strs.Capital(strs.Filled(name, "A project"))
	if root != "" {
		what += " in " + fsx.Tilde(root)
	}
	return what + ", " + Source(manifest)
}

// Took formats a duration in seconds rounded to 0.1s.
func Took(seconds float64) string {
	return strs.Span(time.Duration(seconds * float64(time.Second)).Round(100 * time.Millisecond))
}

// Answered formats a sentence describing whether the started app responded at url.
func Answered(url string, ready bool, status int32, failure string) string {
	switch {
	case ready:
		return fmt.Sprintf("The app responded at %s with HTTP status %d.", url, status)
	case failure != "":
		return fmt.Sprintf("The app did not respond at %s: %s.", url, strings.TrimSuffix(failure, "."))
	}
	return fmt.Sprintf("The app did not respond at %s in time.", url)
}
