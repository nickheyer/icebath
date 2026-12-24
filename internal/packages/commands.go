package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// InstallArgs specifies the programs and Python sets to install, or all required and default packages when empty.
type InstallArgs struct {
	Names []string
	// Optional default programs the profile declines before a default install. Installing one by name opts back in.
	Without []string
	// Target to stage the named programs for instead of this machine, without recording them as installed.
	Target string
	// Trusts each installed program's recorded digest instead of re-hashing its files.
	Trust bool
}

// refusal returns the user-facing reason a combination of install arguments is invalid, or "".
func (h *Packages) refusal(a InstallArgs) string {
	if a.Target != "" {
		if !slices.Contains(Targets, a.Target) && !slices.Contains(AndroidTargets, a.Target) {
			return fmt.Sprintf("Unknown target %s. Known targets are %s.", a.Target, strs.And(strs.Unique(slices.Concat(Targets,
				AndroidTargets))))
		}
		if len(a.Names) == 0 {
			return "Staging for another target needs the programs to stage."
		}
		if len(a.Without) > 0 {
			return "Staging for another target cannot also leave out default programs."
		}
	}
	if len(a.Without) == 0 {
		return ""
	}
	if len(a.Names) > 0 {
		return "Leaving out default programs applies to the default install, so it cannot be combined with program names."
	}
	var defaults, unknown []string
	for _, name := range h.Names() {
		if p, _ := h.Package(name); p.Default && !p.Internal {
			defaults = append(defaults, name)
		}
	}
	for _, name := range a.Without {
		if !slices.Contains(defaults, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("Only optional default programs (%s) can be left out, not %s.", strs.And(defaults), strs.And(unknown))
	}
	return ""
}

// Install installs named programs and Python sets for the active profile, or all required and non-excluded default packages when empty.
// It returns whether all requested installations succeeded.
func (h *Packages) Install(ctx context.Context, cfg *config.Config, a InstallArgs, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindInstall, a.Names, r)
	defer receipt.settle()
	ok, err := h.install(ctx, cfg, a, reporter(r))
	receipt.finish(ok && err == nil)
	return ok, err
}

func (h *Packages) install(ctx context.Context, cfg *config.Config, a InstallArgs, r Reporter) (bool, error) {
	if why := h.refusal(a); why != "" {
		r.Line(why, ToneBad)
		return false, nil
	}
	if a.Target != "" {
		return h.stageAll(ctx, cfg, strs.Unique(a.Names), a.Target, r)
	}
	if len(a.Without) > 0 {
		// Declines persist before anything installs, so later default installs and updates leave them out too.
		err := h.choose(cfg.Profile(), func(c choices) {
			for _, name := range a.Without {
				c.removed[name] = true
			}
		})
		if err != nil {
			return false, err
		}
		r.Line(fmt.Sprintf("Leaving %s out of default installs for this profile.", strs.And(strs.Unique(a.Without))), ToneDetail)
	}
	keepings, asked := h.keepingsIn(cfg, strs.Unique(a.Names))
	for _, k := range keepings {
		r.Line(k.Title+" is already downloaded, and its feature re-downloads it automatically when removed.", ToneDetail)
	}
	if len(keepings) > 0 && len(asked) == 0 {
		return true, nil
	}
	names, sets, unknown := h.split(asked)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("Unknown program %s. /programs lists the programs.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	bare := len(a.Names) == 0
	l := h.lock()
	if bare {
		var err error
		if names, err = h.required(l.names()); err != nil {
			return false, err
		}
		// A Nix package supplies its programs on PATH, so only the ones it lacks are fetched.
		names = slices.DeleteFunc(names, func(name string) bool {
			p, _ := h.Package(name)
			if found := h.provided(cfg, p); found != "" {
				r.Line(fmt.Sprintf("%s is supplied by the Nix package at %s.", name, found), ToneDetail)
				return true
			}
			return false
		})
	}
	installed, failures, err := h.installWith(ctx, cfg, names, a.Trust, r)
	if err != nil {
		return false, err
	}
	ok := failures == 0
	if bare && ok {
		if problems := h.drift(cfg); len(problems) > 0 {
			verb, them := "are", "them"
			if len(problems) == 1 {
				verb, them = "is", "it"
			}
			r.Line(fmt.Sprintf("%s %s still missing or out of date and not on PATH. /programs check %s repairs %s.", strs.And(problems), verb,
				strings.Join(problems, " "), them), ToneBad)
			ok = false
		}
	}
	for _, name := range sets {
		e, _ := h.extra(name)
		r.Line("Installing "+e.Title+"...", ToneStep)
		if _, err := h.ProvisionExtra(ctx, cfg, e.Name, r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, e.Title, err)
			ok = false
			continue
		}
		installed = append(installed, e.Name)
		r.Line("Installed "+e.Title+".", ToneGood)
		receiptOf(ctx).step(e.Title, true, "Installed", "")
	}
	if !bare && len(installed) > 0 {
		err := h.choose(cfg.Profile(), func(c choices) {
			for _, name := range installed {
				delete(c.removed, name)
				c.used[name] = true
			}
		})
		if err != nil {
			return false, err
		}
	}
	if bare {
		c, err := h.choicesOf(cfg.Profile())
		if err != nil {
			return false, err
		}
		if err := h.installDefaults(ctx, cfg, h.defaults(l.names(), c.removed), a.Trust, r); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// split partitions names into packages, Python extras, and unknown names.
func (h *Packages) split(names []string) (packages, sets, unknown []string) {
	for _, name := range names {
		if p, err := h.Package(name); err == nil {
			packages = append(packages, p.Name)
		} else if e, ok := h.extra(name); ok {
			sets = append(sets, e.Name)
		} else {
			unknown = append(unknown, name)
		}
	}
	return packages, sets, unknown
}

// installNames installs each package under a single store lock, runs any post-install settle hooks, and returns ready names and the failure count.
func (h *Packages) installNames(ctx context.Context, cfg *config.Config, names []string, r Reporter) ([]string, int, error) {
	return h.installWith(ctx, cfg, names, false, r)
}

// installWith installs names like installNames, trusting recorded digests of installed entries instead of re-hashing them when trust is set.
func (h *Packages) installWith(ctx context.Context, cfg *config.Config, names []string, trust bool, r Reporter) ([]string, int, error) {
	op := &operation{store: h.store(), checked: map[string]bool{}, trust: trust}
	defer op.close()
	var installed []string
	failures := 0
	for _, name := range names {
		bar := newProgress(r, name)
		step := func(_, stage string, done, total int64, label string) { bar.report(stage, done, total, label) }
		_, err := h.Ensure(ctx, cfg, name, Ensuring{Explicit: true, Step: step, Report: r, op: op})
		bar.finish()
		if err == nil {
			installed = append(installed, name)
			continue
		}
		if _, ok := errors.AsType[*InstallError](err); !ok {
			if _, unknown := errors.AsType[*UnknownError](err); !unknown {
				return installed, failures, err
			}
			err = Failure(name, err.Error(), "/programs lists the programs.")
		}
		failed(ctx, r, name, err)
		failures++
	}
	op.close()
	var ready []string
	for _, name := range installed {
		p, _ := h.Package(name)
		got, err := h.installed(p, false)
		if err != nil {
			return ready, failures, err
		}
		version := ""
		if got != nil {
			version = got.Version
		}
		if settle := h.settleOf(name); settle != nil && got != nil && got.Binary != "" {
			if err := settle(ctx, cfg, got.Binary, r); err != nil {
				r.Line(fmt.Sprintf("%s installed, but post-install setup failed: %s", name, strs.Full(err.Error())), ToneBad)
				receiptOf(ctx).step(name, false, err.Error(), "")
				failures++
				continue
			}
		}
		r.Line(strings.TrimSpace("Installed "+name+" "+version)+".", ToneGood)
		receiptOf(ctx).step(name, true, version, "")
		ready = append(ready, name)
	}
	return ready, failures, nil
}

// installDefaults installs optional default packages one by one, logging warnings instead of failing the overall install.
func (h *Packages) installDefaults(ctx context.Context, cfg *config.Config, names []string, trust bool, r Reporter) error {
	for _, name := range names {
		_, failures, err := h.installWith(ctx, cfg, []string{name}, trust, r)
		if err != nil {
			return err
		}
		if failures != 0 {
			message := fmt.Sprintf("%s is optional and could not be installed. Features requiring it remain unavailable until /programs install "+
				"%s installs it.", name, name)
			r.Line(message, ToneWarn)
			receiptOf(ctx).warn(message)
		}
	}
	return nil
}

// drift returns required packages that are missing or not installed at their pinned versions.
func (h *Packages) drift(cfg *config.Config) []string {
	l := h.lock()
	target := CurrentTarget()
	var problems []string
	for _, name := range l.names() {
		p, err := h.Package(name)
		if err != nil || p.optionalOn(target) || p.Internal || p.unavailable(target) != "" || h.provided(cfg, p) != "" {
			continue
		}
		if loc, err := h.located(p, l, target, locating{}); err == nil && loc == nil {
			problems = append(problems, name)
		}
	}
	return problems
}

// Remove removes programs and Python sets from the active profile and deletes shared entries unused by other profiles.
// It returns whether all removals succeeded.
func (h *Packages) Remove(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindRemove, names, r)
	defer receipt.settle()
	ok, err := h.remove(ctx, cfg, strs.Unique(names), reporter(r))
	receipt.finish(ok && err == nil)
	return ok, err
}

func (h *Packages) remove(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	keepings, names := h.keepingsIn(cfg, names)
	removed := removeKeepings(keepings, r)
	if len(keepings) > 0 && len(names) == 0 {
		return removed, nil
	}
	programs, sets, unknown := h.split(names)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("Unknown program %s.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	// Image-pinned programs cannot be modified.
	programs, kept := h.unpinned(programs, r)
	profile := cfg.Profile()
	for _, name := range sets {
		e, _ := h.extra(name)
		standing, err := h.extraStanding(e, CurrentTarget())
		if err != nil {
			return false, err
		}
		if err := h.choose(profile, func(c choices) { delete(c.used, e.Name) }); err != nil {
			return false, err
		}
		if !standing.installed() {
			r.Line(e.Title+" is not installed.", ToneDetail)
			receiptOf(ctx).step(e.Title, true, "Removed", "")
			continue
		}
		if h.usedElsewhere(profile, e.Name) {
			r.Line("Other profiles use "+e.Title+", so it was kept on disk.", ToneGood)
			receiptOf(ctx).step(e.Title, true, "Kept for other profiles", "")
			continue
		}
		if err := h.RemoveExtra(ctx, e.Name); err != nil {
			return false, err
		}
		r.Line("Removed "+e.Title+".", ToneGood)
		receiptOf(ctx).step(e.Title, true, "Removed", "")
	}
	if len(programs) == 0 {
		return kept, nil
	}
	listed, err := h.List(cfg)
	if err != nil {
		return false, err
	}
	known := map[string]Program{}
	for _, program := range listed {
		if !program.Python {
			known[program.Name] = program
		}
	}
	ok := kept
	for _, name := range programs {
		p, _ := h.Package(name)
		program := known[name]
		switch {
		case p.Internal || !p.optionalOn(CurrentTarget()):
			r.Line(fmt.Sprintf("icebath requires %s, so it cannot be removed.", name), ToneBad)
			ok = false
			continue
		case len(program.NeededBy) > 0:
			verb := "needs"
			if len(program.NeededBy) > 1 {
				verb = "need"
			}
			r.Line(fmt.Sprintf("%s %s %s, so it cannot be removed.", strs.And(program.NeededBy), verb, name), ToneBad)
			ok = false
			continue
		}
		err := h.choose(profile, func(c choices) {
			delete(c.used, name)
			if p.Default {
				c.removed[name] = true
			}
		})
		if err != nil {
			return false, err
		}
		was, kept := program.Standing.installed(), h.usedElsewhere(profile, name)
		if was && !kept {
			if err := h.removePackage(ctx, p, r); err != nil {
				return false, err
			}
		}
		switch {
		case was && kept && p.Default:
			r.Line("Other profiles use "+name+", so it was kept on disk. Future installs in this profile will skip it.", ToneGood)
		case was && kept:
			r.Line("Other profiles use "+name+", so it was kept on disk.", ToneGood)
		case was && p.Default:
			r.Line("Removed "+name+". Future installs in this profile will skip it until reinstalled.", ToneGood)
		case was:
			r.Line("Removed "+name+".", ToneGood)
		case p.Default:
			r.Line(name+" is not installed. Future installs in this profile will skip it.", ToneGood)
		default:
			r.Line(name+" is not installed.", ToneDetail)
		}
		detail := "Removed"
		if was && kept {
			detail = "Kept for other profiles"
		}
		receiptOf(ctx).step(name, true, detail, "")
	}
	return ok, nil
}

// removePackage removes a package from facts.json under the store lock and deletes or defers cleanup of its store entry.
func (h *Packages) removePackage(ctx context.Context, p *Package, r Reporter) error {
	s := h.store()
	release, err := s.lock(ctx, r)
	if err != nil {
		return err
	}
	defer release()
	f, err := readFacts(s.root, true)
	if err != nil {
		return err
	}
	rows := f.variants(p.Name)
	// Only this installation's claim goes. Pins other icebath installations on this machine still hold stay.
	if err := f.release(p.Name, owner(s.root)); err != nil {
		return err
	}
	inUse := f.entries()
	for _, row := range rows {
		if !inUse[row.Entry] {
			s.discard(row.Entry)
		}
	}
	return nil
}

// Env returns environment variable overrides for the named installed packages, or all pinned packages when names is empty.
func (h *Packages) Env(names []string) map[string]string {
	if len(names) == 0 {
		names = h.lock().names()
	}
	return h.EnvFor(names, map[string]string{})
}

// Check verifies named programs and Python sets (or all installed entries when empty), reinstalling missing, outdated, or corrupted entries.
// When names is empty, it also rebuilds broken Python environments and purges corrupt Python cache entries.
func (h *Packages) Check(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindCheck, names, r)
	defer receipt.settle()
	ok, err := h.check(ctx, cfg, strs.Unique(names), reporter(r))
	receipt.finish(ok && err == nil)
	return ok, err
}

func (h *Packages) check(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	keepings, names := h.keepingsIn(cfg, names)
	whole := checkKeepings(keepings, r)
	if len(keepings) > 0 && len(names) == 0 {
		return whole, nil
	}
	programs, sets, unknown := h.split(names)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("Unknown program %s.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	every := len(names) == 0
	l := h.lock()
	target := CurrentTarget()
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return false, err
	}
	if every {
		programs = l.names()
	}
	ok := true
	var again []string
	for _, name := range programs {
		p, err := h.Package(name)
		if err != nil {
			return false, err
		}
		why := ""
		switch h.standing(p, l, f, s, target) {
		case Unsupported:
			if !every {
				r.Line(fmt.Sprintf("%s is unsupported on this system: %s", name, strs.Full(p.unavailable(target))), ToneWarn)
			}
			continue
		case Absent:
			if found := h.provided(cfg, p); found != "" {
				if !every {
					r.Line(fmt.Sprintf("%s is supplied by the Nix package at %s.", name, found), ToneGood)
				}
				continue
			}
			if !every || !p.optionalOn(target) && !p.Internal {
				r.Line(name+" is not installed. /programs install "+name+" installs it.", ToneWarn)
				receiptOf(ctx).step(name, false, "Not installed", "")
				ok = false
			}
			continue
		case Broken:
			why = "is missing files"
		case Outdated:
			why = "does not match its pinned version"
		case Current:
			var pinned *string
			if v, ok := l.version(name); ok {
				pinned = &v
			}
			got, _ := f.pinned(name, pinned, l.identity(name, target)).get(name)
			entry := s.entry(got.Entry)
			if reason := h.verify(p, entry, target); reason != "" {
				why = "failed verification: " + sentenceAbout(reason, name)
				break
			}
			if got.Digest != "" {
				digest, err := treeDigest(entry)
				if err != nil {
					return false, err
				}
				if digest != got.Digest {
					why = "was modified after installation"
					break
				}
			}
			if !p.Internal || !every {
				r.Line(name+" "+got.Version+" works.", ToneGood)
				receiptOf(ctx).step(name, true, "Works", "")
			}
			continue
		}
		r.Line(fmt.Sprintf("%s %s, so it is reinstalled.", name, strings.TrimSuffix(why, ".")), ToneWarn)
		again = append(again, name)
	}
	if len(again) > 0 {
		_, failures, err := h.installNames(ctx, cfg, again, r)
		if err != nil {
			return false, err
		}
		ok = ok && failures == 0
	}
	states, err := h.ExtraStates()
	if err != nil {
		return false, err
	}
	for _, state := range states {
		if !every && !slices.Contains(sets, state.Name) {
			continue
		}
		switch state.Standing {
		case Current:
			broken := ""
			if e, ok := h.extra(state.Name); ok {
				if python, found := h.ExtraPython(state.Name); found {
					if err := probeImports(ctx, python, e.Anchors, proc.Machine()); err != nil {
						broken = err.Error()
					}
				}
			}
			if broken == "" {
				r.Line(state.Title+" works.", ToneGood)
				receiptOf(ctx).step(state.Title, true, "Works", "")
				continue
			}
			if pythonClosure() != nil {
				r.Line(fmt.Sprintf("%s is supplied by the Nix package, but %s. %s", state.Title, broken, nixRepair), ToneBad)
				receiptOf(ctx).step(state.Title, false, broken, "")
				ok = false
				continue
			}
			r.Line(fmt.Sprintf("%s is installed, but %s, so it is reinstalled.", state.Title, broken), ToneWarn)
		case Outdated:
			r.Line(state.Title+" is outdated for the current pins, so it is reinstalled.", ToneWarn)
		case Broken:
			r.Line(state.Title+" is broken, so it is reinstalled.", ToneWarn)
		case Unsupported:
			if !every {
				r.Line(fmt.Sprintf("%s is unsupported on this system: %s", state.Title, strs.Full(state.Unsupported)), ToneWarn)
			}
			continue
		default:
			if !every {
				r.Line(state.Title+" is not installed. /programs install "+state.Name+" installs it.", ToneWarn)
				receiptOf(ctx).step(state.Title, false, "Not installed", "")
				ok = false
			}
			continue
		}
		if _, err := h.ProvisionExtra(ctx, cfg, state.Name, r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, state.Title, err)
			ok = false
			continue
		}
		r.Line("Reinstalled "+state.Title+".", ToneGood)
		receiptOf(ctx).step(state.Title, true, "Reinstalled", "")
	}
	if !every {
		return ok, nil
	}
	rebuilt, err := h.rebuildEnvironments(ctx, cfg, r)
	if err != nil {
		return false, err
	}
	cleared, err := h.clearCache(ctx, cfg, r)
	if err != nil {
		return false, err
	}
	ok = ok && rebuilt && cleared
	if ok {
		r.Line("Everything works.", ToneGood)
	}
	return ok, nil
}

// rebuildEnvironments recreates broken side Python environments for the active profile from their recorded requirements.
func (h *Packages) rebuildEnvironments(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	environments, err := h.recordedEnvironments(cfg)
	if err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, pythonEnvironment, err)
		return false, nil
	}
	ok := true
	for _, env := range environments {
		if env.extra || healthy(filepath.Join(env.root, env.record["generation"].(string), "venv")) {
			continue
		}
		r.Line("Python environment "+env.name+" is broken, so it is rebuilt.", ToneWarn)
		if err := os.Remove(filepath.Join(env.root, "active.json")); err != nil {
			return false, err
		}
		var err error
		if project := env.project(); project != "" {
			_, err = h.projectEnvironment(ctx, cfg, env.root, env.projectOptions(r))
		} else {
			_, err = h.environmentAt(ctx, cfg, env.root, EnvironmentOptions{Name: env.name, Requirements: env.requirements(), Explicit: true, Report: r})
		}
		if err != nil {
			_, known := errors.AsType[*InstallError](err)
			if _, refused := errors.AsType[invalid](err); !known && !refused {
				return false, err
			}
			failed(ctx, r, env.name, err)
			ok = false
			continue
		}
		r.Line("Rebuilt "+env.name+".", ToneGood)
		receiptOf(ctx).step(env.name, true, "Rebuilt", "")
	}
	return ok, nil
}

// clearCache deletes corrupt uv package cache entries, using uv if installed.
func (h *Packages) clearCache(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	cache := h.uvCache()
	corrupt := slices.Sorted(maps.Keys(corruptCached(cache)))
	if len(corrupt) == 0 {
		return true, nil
	}
	r.Line(fmt.Sprintf("Cached downloads for %s are corrupt, so they are deleted.", strs.And(corrupt)), ToneWarn)
	_, _, found, err := h.toolchain(ctx, cfg, false, false, nil)
	if err != nil {
		return false, err
	}
	if found {
		e, err := h.pyenv(ctx, cfg, cache, nil, true, r)
		if err == nil {
			err = e.purge(ctx, corrupt)
		}
		if err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, "Python downloads", err)
			return false, nil
		}
	} else if err := removeCorrupt(ctx, cache, corrupt); err != nil {
		return false, err
	}
	if left := slices.Sorted(maps.Keys(corruptCached(cache))); len(left) > 0 {
		r.Line(fmt.Sprintf("Cached downloads for %s are still corrupt. Stop other icebath installs and run /programs check again.", strs.And(left)),
			ToneBad)
		receiptOf(ctx).step("Python downloads", false, "Still corrupt: "+strs.And(left), "")
		return false, nil
	}
	r.Line("Deleted corrupt cached downloads. They will be re-downloaded when needed.", ToneGood)
	receiptOf(ctx).step("Python downloads", true, "Deleted corrupt cached downloads", "")
	return true, nil
}

// recorded represents a managed Python extra or profile side environment.
type recorded struct {
	name   string
	root   string
	record selection
	extra  bool
}

// requirements returns the recorded package requirements for a side environment.
func (e recorded) requirements() []string {
	return e.listed("requirements")
}

// listed returns the strings recorded under key.
func (e recorded) listed(key string) []string {
	var out []string
	if listed, ok := e.record[key].([]any); ok {
		for _, item := range listed {
			out = append(out, fmt.Sprint(item))
		}
	}
	return out
}

// projectOptions returns the options that rebuild a locked project environment as it was recorded.
func (e recorded) projectOptions(r Reporter) EnvironmentOptions {
	return EnvironmentOptions{Name: e.name, Project: e.project(), Extras: e.listed("extras"), Groups: e.listed("groups"), Explicit: true, Report: r}
}

// project returns the locked project directory a side environment installs the dependencies of, or "" for a requirements environment.
func (e recorded) project() string {
	project, _ := e.record["project"].(string)
	return project
}

// recordedEnvironments returns all managed Python extras and profile side environments.
func (h *Packages) recordedEnvironments(cfg *config.Config) ([]recorded, error) {
	var out []recorded
	collect := func(dir string, extra bool) error {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			root := filepath.Join(dir, entry.Name())
			if !entry.IsDir() {
				continue
			}
			record, err := selected(root)
			if err != nil {
				return err
			}
			if len(record) > 0 {
				out = append(out, recorded{name: entry.Name(), root: root, record: record, extra: extra})
			}
		}
		return nil
	}
	if err := collect(h.extrasRoot(), true); err != nil {
		return nil, err
	}
	if err := collect(environmentsDir(cfg), false); err != nil {
		return nil, err
	}
	return out, nil
}

// Clean removes unreferenced store entries, stale download partials, unused Termux indexes, and old Python environment generations.
func (h *Packages) Clean(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindClean, nil, r)
	defer receipt.settle()
	err := h.clean(ctx, cfg, reporter(r))
	receipt.finish(err == nil)
	return err == nil, err
}

func (h *Packages) clean(ctx context.Context, cfg *config.Config, r Reporter) error {
	s := h.store()
	removed, kept := 0, 0
	if fsx.IsDir(s.root) || fsx.IsDir(s.partials) {
		release, err := s.lock(ctx, r)
		if err != nil {
			return err
		}
		f, err := readFacts(s.root, false)
		if err == nil {
			err = f.forget(func(name string) bool {
				_, declared := h.Package(name)
				return declared == nil
			})
		}
		if err == nil {
			// Pins of icebath installations that no longer exist are released in the same pass, and their records go with them.
			err = f.dropDead(h.livePin(s.root, h.lock()))
			sweepInstalls(s.root)
		}
		if err != nil {
			release()
			return err
		}
		keep := f.entries()
		kept = len(keep)
		if err := collectPartials(s.partials); err != nil {
			release()
			return err
		}
		removed = s.reclaim()
		entries, _ := os.ReadDir(s.root)
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() || (strings.HasPrefix(name, ".") && !strings.HasPrefix(name, ".staging-")) || keep[name] {
				continue
			}
			r.Status("Deleting " + name + "...")
			_ = removeTree(s.entry(name))
			removed++
		}
		// Remove Termux repository indexes once no installed store package uses Termux.
		if fsx.IsDir(h.termuxCache()) && !h.termuxInstalled() {
			r.Status("Deleting Termux repository indexes...")
			if err := removeTree(h.termuxCache()); err == nil {
				removed++
			}
		}
		release()
	}
	generations := 0
	for _, dir := range []string{h.extrasRoot(), environmentsDir(cfg)} {
		roots, _ := os.ReadDir(dir)
		for _, root := range roots {
			n, err := collectGenerations(ctx, filepath.Join(dir, root.Name()), 24*time.Hour)
			if err != nil {
				return err
			}
			generations += n
		}
	}
	detail := fmt.Sprintf("Deleted %s and %s, and kept %s.", strs.Count(removed, "unused download"), strs.Count(generations, "old Python environment"),
		strs.Count(kept, "installed program"))
	r.Line(detail, ToneGood)
	receiptOf(ctx).step("Downloads", true, detail, "")
	h.pruneCache(ctx, r)
	return nil
}

// pruneCache removes Python package cache entries no environment can use any more, when uv is installed and the cache exists.
func (h *Packages) pruneCache(ctx context.Context, r Reporter) {
	cache := h.uvCache()
	p, err := h.Package(UV)
	if err != nil || !fsx.IsDir(cache) {
		return
	}
	got, err := h.installed(p, true)
	if err != nil || got == nil || got.Binary == "" {
		return
	}
	r.Status("Pruning the Python package cache...")
	env := proc.Machine()
	env["UV_CACHE_DIR"] = cache
	out, err := run(ctx, command{argv: []string{got.Binary, "cache", "prune", "--no-config"}, env: env, timeout: 30 * time.Minute})
	r.Status("")
	switch {
	case err != nil:
		r.Line("Could not prune the Python package cache: "+strs.Full(err.Error()), ToneWarn)
	case out.code != 0:
		r.Line("Could not prune the Python package cache: "+strs.Full(strs.Line(out.stderr+out.stdout)), ToneWarn)
	default:
		r.Line("Pruned unused entries from the Python package cache.", ToneGood)
		receiptOf(ctx).step("Python package cache", true, "Pruned", "")
	}
}

// livePin reports whether a recorded row is still pinned: it has no owners (written before ownership was recorded, so nothing proves it
// dead), it matches this installation's own lock, or an installation that claimed it still exists.
func (h *Packages) livePin(root string, l *lockfile) func(name string, row fact) bool {
	return func(name string, row fact) bool {
		if len(row.Owners) == 0 {
			return true
		}
		if version, ok := l.version(name); ok && row.Version == version {
			id := l.identity(name, row.Target)
			if id == nil || id.target == row.Target && slices.Equal(id.digests, row.Artifacts) {
				return true
			}
		}
		return slices.ContainsFunc(row.Owners, func(id string) bool { return alive(root, id) })
	}
}

// collectGenerations deletes unselected environment generations older than minAge under the root lock. It waits at most 10 seconds for
// that lock, and no longer than ctx lasts.
func collectGenerations(ctx context.Context, root string, minAge time.Duration) (int, error) {
	if !fsx.IsDir(root) {
		return 0, nil
	}
	release, err := fsx.Lock(ctx, filepath.Join(root, installLock), 10*time.Second)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer release()
	record, err := selected(root)
	if err != nil {
		return 0, err
	}
	entries, _ := os.ReadDir(root)
	removed := 0
	generated := generationName()
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !generated.MatchString(entry.Name()) ||
			entry.Name() == record["generation"] || time.Since(info.ModTime()) < minAge {
			continue
		}
		if err := removeTree(filepath.Join(root, entry.Name())); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// Newer describes a pending package update or lookup failure.
type Newer struct {
	Name string
	// Current pinned version (empty if unpinned) and latest upstream version.
	Pinned, Newest string
	// True when upstream rebuilt the same pinned version with updated downloads.
	Rebuilt bool
	// Error message if the latest version lookup failed.
	Failure string
}

// Plan summarizes pending updates across packages, Python sets, side environments, and Node trees.
type Plan struct {
	// Packages with available updates or lookup failures.
	Packages []Newer
	// Python sets that would be re-resolved or reinstalled.
	Sets []string
	// Python packages in profile side environments that would be upgraded.
	Environments []string
	// Node packages in tracked directories that would be updated.
	Node []string
	// Node packages whose newer versions the minimum release age holds back, as name@version.
	Held []string
}

// Updates checks upstream versions and returns an update Plan without modifying any state.
func (h *Packages) Updates(ctx context.Context, cfg *config.Config, names []string) (*Plan, error) {
	programs, sets, unknown := h.split(strs.Unique(names))
	if len(unknown) > 0 {
		return nil, &UnknownError{Name: strs.Or(unknown)}
	}
	plan := &Plan{}
	if len(programs) > 0 || len(names) == 0 {
		decisions, err := h.decide(ctx, cfg, h.lock(), programs, nil)
		if err != nil {
			return nil, err
		}
		for _, d := range decisions {
			switch {
			case d.failure != "":
				plan.Packages = append(plan.Packages, Newer{Name: d.name, Pinned: strs.Deref(d.locked), Failure: d.failure})
			case d.changed():
				plan.Packages = append(plan.Packages, Newer{Name: d.name, Pinned: strs.Deref(d.locked), Newest: *d.version,
					Rebuilt: d.locked != nil && *d.version == *d.locked})
			}
		}
	}
	for _, name := range sets {
		e, _ := h.extra(name)
		plan.Sets = append(plan.Sets, e.Title)
	}
	if len(names) > 0 {
		return plan, nil
	}
	states, err := h.ExtraStates()
	if err != nil {
		return nil, err
	}
	for _, state := range states {
		if state.Standing == Outdated || state.Standing == Broken {
			plan.Sets = append(plan.Sets, state.Title)
		}
	}
	environments, err := h.recordedEnvironments(cfg)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, env := range environments {
		for _, req := range env.requirements() {
			if name := requirementName(req); !env.extra && name != "" && !seen[name] {
				seen[name] = true
				plan.Environments = append(plan.Environments, name)
			}
		}
	}
	slices.Sort(plan.Environments)
	plan.Node = h.nodePackages(cfg)
	plan.Held = h.heldBack(ctx, cfg, h.trees(cfg))
	return plan, nil
}

// requirementHead matches the package name prefix of a PEP 508 requirement.
var requirementHead = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._-]*`)

func requirementName(requirement string) string {
	return requirementHead().FindString(strings.TrimSpace(requirement))
}

// nodePackages returns sorted dependency names from package.json across tracked Node directories.
func (h *Packages) nodePackages(cfg *config.Config) []string {
	seen := map[string]bool{}
	for _, tree := range h.trees(cfg) {
		data, err := os.ReadFile(filepath.Join(tree, "package.json"))
		if err != nil {
			continue
		}
		var doc struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if json.Unmarshal(data, &doc) == nil {
			for name := range doc.Dependencies {
				seen[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// decide concurrently resolves latest upstream versions for names (or all updatable packages when empty) on the current target.
func (h *Packages) decide(ctx context.Context, cfg *config.Config, l *lockfile, names []string, r Reporter) ([]*decision, error) {
	target := CurrentTarget()
	named := len(names) > 0
	if !named {
		for _, name := range l.names() {
			p, err := h.Package(name)
			if err != nil {
				return nil, err
			}
			if !p.Internal || name == UV {
				names = append(names, name)
			}
		}
	}
	decided := make([]*decision, len(names))
	var lookups []lookup
	for i, name := range names {
		p, err := h.Package(name)
		if err != nil {
			return nil, err
		}
		var locked *string
		if v, ok := l.version(name); ok {
			locked = &v
		}
		if reason := p.Missing(target); reason != "" {
			if named {
				decided[i] = &decision{name: name, locked: locked, style: p.style(), failure: "Unsupported on this system: " + reason}
			}
			continue
		}
		lookups = append(lookups, lookup{at: i, p: p, locked: locked, pinned: l.pins[name].For(target)})
	}
	decided, _ = remembering(ctx, cfg, func(cfg *config.Config) ([]*decision, error) { return h.lookUp(cfg, lookups, target, decided, r), nil })
	if r != nil {
		r.Status("")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var decisions []*decision
	for _, d := range decided {
		if d != nil {
			decisions = append(decisions, d)
		}
	}
	return decisions, nil
}

// Maximum concurrent upstream version lookups.
const lookingUp = 8

// lookup represents a single package version-check job.
type lookup struct {
	at     int
	p      *Package
	locked *string
	pinned Archives
}

// lookUp executes version lookups with bounded concurrency and stores each decision at its original index.
func (h *Packages) lookUp(cfg *config.Config, lookups []lookup, target string, decided []*decision, r Reporter) []*decision {
	done := make(chan int)
	slots := make(chan struct{}, lookingUp)
	for k, job := range lookups {
		go func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			resolve := resolvePackage
			if job.p.termux(target) {
				resolve = h.resolveTermux
			}
			d, err := resolve(cfg, job.p, target, job.locked, job.pinned)
			if err != nil {
				d = &decision{name: job.p.Name, locked: job.locked, style: job.p.style(), failure: err.Error()}
			}
			decided[job.at] = d
			done <- k
		}()
	}
	finished := make([]bool, len(lookups))
	first := 0
	tell := func() {
		for first < len(lookups) && finished[first] {
			first++
		}
		if r != nil && first < len(lookups) {
			r.Status("Checking latest version of " + lookups[first].p.Name + "...")
		}
	}
	tell()
	for range lookups {
		finished[<-done] = true
		tell()
	}
	return decided
}

// Update updates named packages and Python sets (or all updatable tools, environments, and Node trees when empty).
// It returns whether all updates succeeded.
func (h *Packages) Update(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindUpdate, names, r)
	defer receipt.settle()
	ok, err := h.update(ctx, cfg, strs.Unique(names), reporter(r))
	receipt.finish(ok && err == nil)
	return ok, err
}

func (h *Packages) update(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	programs, sets, unknown := h.split(names)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("Unknown program %s.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	ok := true
	if len(programs) > 0 || len(names) == 0 {
		l := h.lock()
		decisions, err := h.decide(ctx, cfg, l, programs, r)
		if err != nil {
			return false, err
		}
		var changed []*decision
		for _, d := range decisions {
			switch {
			case d.changed() && h.pinnedBy(d.name) != "":
				// Image-pinned programs keep their built-in versions.
				r.Line(h.pinnedBy(d.name), ToneDetail)
				receiptOf(ctx).step(d.name, true, "Pinned by image", "")
			case d.failure != "":
				r.Line(fmt.Sprintf("Could not check latest version of %s. %s", d.name, sentenceAbout(d.failure, d.name)), ToneBad)
				receiptOf(ctx).step(d.name, false, d.failure, "")
				ok = false
			case d.changed():
				changed = append(changed, d)
			}
		}
		pinned, err := h.applyPins(ctx, cfg, changed, l, len(programs) > 0, r)
		if err != nil {
			return false, err
		}
		ok = ok && pinned
	}
	if len(sets) > 0 {
		updated, err := h.updateSets(ctx, cfg, sets, r)
		if err != nil {
			return false, err
		}
		ok = ok && updated
	}
	if len(names) == 0 {
		refreshed, err := h.refreshPython(ctx, cfg, r)
		if err != nil {
			return false, err
		}
		node := h.refreshNode(ctx, cfg, r)
		ok = ok && refreshed && node
	}
	return ok, nil
}

// applyPins resolves artifacts for updated packages, saves lock.json, and installs the updated packages. An update that named its
// programs installs each of them. An update over every program installs only the programs on this computer, working or broken, so it
// never downloads a program nobody installed. A program that is not on this computer keeps its new pin and gets that version when it
// is installed.
func (h *Packages) applyPins(ctx context.Context, cfg *config.Config, changed []*decision, l *lockfile, named bool, r Reporter) (bool,
	error) {
	if len(changed) == 0 {
		r.Line("Every program is up to date.", ToneGood)
		return true, nil
	}
	s, target := h.store(), CurrentTarget()
	f, err := readFacts(s.root, false)
	if err != nil {
		return false, err
	}
	ok := true
	var pinned, installing []string
	var parked []*decision
	for _, d := range changed {
		p, err := h.Package(d.name)
		if err != nil {
			return false, err
		}
		artifacts, err := pinArtifacts(ctx, cfg, p, d, l.pins[d.name].For(target), r)
		if err != nil {
			detail := err.Error()
			if he, ok := errors.AsType[*HTTPError](err); ok && he.URL != "" {
				detail = fmt.Sprintf("%s, from %s", err, he.URL)
			}
			r.Line(fmt.Sprintf("Could not update %s to %s. %s", d.name, *d.version, sentenceAbout(detail, d.name)), ToneBad)
			receiptOf(ctx).step(d.name, false, detail, "")
			ok = false
			continue
		}
		present := named || h.standing(p, l, f, s, target).installed()
		l.set(d.name, *d.version, artifacts)
		pinned = append(pinned, d.name)
		if !present {
			parked = append(parked, d)
			continue
		}
		installing = append(installing, d.name)
		if d.locked != nil && *d.locked != "" && *d.locked != *d.version {
			r.Line(fmt.Sprintf("Updating %s from %s to %s.", d.name, *d.locked, *d.version), ToneStep)
		} else {
			r.Line(fmt.Sprintf("Refreshing %s %s downloads.", d.name, *d.version), ToneStep)
		}
	}
	r.Status("")
	if len(pinned) == 0 {
		return false, nil
	}
	if err := l.save(); err != nil {
		return false, err
	}
	for _, d := range parked {
		r.Line(fmt.Sprintf("Pinned %s to %s. It is not installed on this computer, so it gets that version when it is installed.", d.name,
			*d.version), ToneGood)
		receiptOf(ctx).step(d.name, true, *d.version, "")
	}
	if len(installing) == 0 {
		return ok, nil
	}
	_, failures, err := h.installNames(ctx, cfg, installing, r)
	if err != nil {
		return false, err
	}
	return ok && failures == 0, nil
}

// updateSets re-resolves named Python sets to latest compatible packages and reinstalls any installed sets that changed.
func (h *Packages) updateSets(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	var titles []string
	for _, name := range names {
		e, _ := h.extra(name)
		titles = append(titles, e.Title)
	}
	r.Line("Resolving newer Python packages for "+strs.And(titles)+"...", ToneStep)
	moved, err := h.relock(ctx, cfg, names, r)
	if err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, strs.And(titles), err)
		return false, nil
	}
	ok := true
	target := CurrentTarget()
	for _, name := range names {
		e, _ := h.extra(name)
		standing, err := h.extraStanding(e, target)
		if err != nil {
			return false, err
		}
		switch {
		case !slices.Contains(moved, e.Name) && standing != Outdated && standing != Broken:
			r.Line(e.Title+" is up to date.", ToneGood)
			receiptOf(ctx).step(e.Title, true, "Up to date", "")
			continue
		case !standing.installed():
			r.Line(e.Title+" updated. New packages will apply when installed.", ToneGood)
			receiptOf(ctx).step(e.Title, true, "Re-resolved", "")
			continue
		}
		r.Line("Reinstalling "+e.Title+" with updated packages...", ToneStep)
		if _, err := h.ProvisionExtra(ctx, cfg, e.Name, r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, e.Title, err)
			ok = false
			continue
		}
		r.Line("Updated "+e.Title+".", ToneGood)
		receiptOf(ctx).step(e.Title, true, "Updated", "")
	}
	return ok, nil
}

// refreshPython reinstalls outdated or broken Python sets and upgrades profile side environments.
func (h *Packages) refreshPython(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	states, err := h.ExtraStates()
	if err != nil {
		return false, err
	}
	ok := true
	for _, state := range states {
		if state.Standing != Outdated && state.Standing != Broken {
			continue
		}
		r.Line("Reinstalling "+state.Title+" with current pins...", ToneStep)
		if _, err := h.ProvisionExtra(ctx, cfg, state.Name, r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, state.Title, err)
			ok = false
			continue
		}
		r.Line("Reinstalled "+state.Title+".", ToneGood)
		receiptOf(ctx).step(state.Title, true, "Reinstalled", "")
	}
	environments, err := h.recordedEnvironments(cfg)
	if err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, pythonEnvironment, err)
		return false, nil
	}
	for _, env := range environments {
		if env.extra {
			continue
		}
		if project := env.project(); project != "" {
			// A locked project environment follows its project's lock, so updating means re-syncing to the lock as it is now.
			r.Line("Syncing "+env.name+" with the lock of "+project+"...", ToneStep)
			if _, err := h.projectEnvironment(ctx, cfg, env.root, env.projectOptions(r)); err != nil {
				if _, known := errors.AsType[*InstallError](err); !known {
					if _, refused := errors.AsType[invalid](err); !refused {
						return false, err
					}
				}
				failed(ctx, r, env.name, err)
				ok = false
				continue
			}
			r.Line(env.name+" is up to date.", ToneGood)
			receiptOf(ctx).step(env.name, true, "Updated", "")
			continue
		}
		r.Line("Updating "+env.name+" to latest compatible packages...", ToneStep)
		if err := h.upgrade(ctx, cfg, env.name, env.root, env.requirements(), r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, env.name, err)
			ok = false
			continue
		}
		r.Line(env.name+" is up to date.", ToneGood)
		receiptOf(ctx).step(env.name, true, "Updated", "")
	}
	return ok, nil
}

// upgrade rebuilds a side environment with upgraded dependencies and switches active.json if healthy.
func (h *Packages) upgrade(ctx context.Context, cfg *config.Config, name, root string, requirements []string, r Reporter) error {
	release, err := fsx.Lock(ctx, filepath.Join(root, installLock), -1)
	if err != nil {
		return err
	}
	defer release()
	_, python, _, err := h.toolchain(ctx, cfg, true, true, r)
	if err != nil {
		return err
	}
	generation := filepath.Join(root, "gen-"+strs.Random(16))
	if err := os.Mkdir(generation, 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(generation, "pyproject.toml"), sideProject(requirements), 0o666); err != nil {
		removeQuiet(generation)
		return err
	}
	if _, err := h.buildProject(ctx, cfg, generation, fsx.Resolved(python), true, 0, true, r); err != nil {
		removeQuiet(generation)
		return err
	}
	record, err := selected(root)
	if err != nil {
		removeQuiet(generation)
		return err
	}
	record["generation"] = filepath.Base(generation)
	return writeJSON(filepath.Join(root, "active.json"), record)
}

// refreshNode runs npm update in all tracked Node directories for the active profile.
func (h *Packages) refreshNode(ctx context.Context, cfg *config.Config, r Reporter) bool {
	trees := slices.DeleteFunc(h.trees(cfg), func(tree string) bool { return !fsx.IsFile(filepath.Join(tree, "package.json")) })
	if len(trees) == 0 {
		return true
	}
	runner, err := h.Ensure(ctx, cfg, NPM, Ensuring{Explicit: true, Report: r})
	npm := ""
	if err == nil {
		npm = Which("npm", runner.Env[pathKey(runner.Env)])
	}
	if npm == "" {
		r.Line("npm or Node is not installed, so Node packages were not updated. /programs install "+Node+" "+NPM+" installs them.", ToneBad)
		receiptOf(ctx).step("Node packages", false, "npm or Node is not installed", "")
		return false
	}
	runner.Env = npmEnv(filepath.Join(h.storeRoot(), ".npm-cache"), h.dir(), runner.Env)
	ok := true
	for _, tree := range trees {
		r.Status("Updating Node packages in " + tree + "...")
		if failure := h.updateTree(ctx, cfg, runner, npm, tree, r); failure != nil {
			failed(ctx, r, tree, failure)
			ok = false
			continue
		}
		r.Line("Updated Node packages in "+tree+".", ToneGood)
		receiptOf(ctx).step(tree, true, "Updated", "")
	}
	r.Status("")
	// Exceptions whose versions no lock holds any more leave with the update that moved past them.
	dropped, err := h.pruneExemptions(cfg, trees)
	switch {
	case err != nil:
		r.Line("Could not remove release age exceptions that are no longer needed: "+strs.Full(err.Error()), ToneWarn)
	case len(dropped) > 0:
		r.Line(fmt.Sprintf("Removed release age exceptions no Node project holds any more: %s.", strs.And(dropped)), ToneDetail)
	}
	return ok
}

// Pin pins a package to version (or restores the default build pin when empty) and reinstalls it if currently installed.
// Pinning Python also re-resolves Python sets for that version.
func (h *Packages) Pin(ctx context.Context, cfg *config.Config, name, version string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := h.begin(ctx, cfg, KindPin, []string{name}, r)
	defer receipt.settle()
	ok, err := h.pin(ctx, cfg, name, strings.TrimSpace(version), reporter(r))
	receipt.finish(ok && err == nil)
	return ok, err
}

func (h *Packages) pin(ctx context.Context, cfg *config.Config, name, version string, r Reporter) (bool, error) {
	p, err := h.Package(name)
	if err != nil {
		if e, ok := h.extra(name); ok {
			return h.resetSet(ctx, cfg, e, version, r)
		}
		r.Line(fmt.Sprintf("Unknown program %s.", name), ToneBad)
		return false, nil
	}
	name = p.Name
	if p.Internal {
		r.Line(name+" is an internal icebath tool and cannot be re-pinned.", ToneBad)
		return false, nil
	}
	if strings.ContainsFunc(version, unicode.IsSpace) {
		r.Line(fmt.Sprintf("A version has no spaces, so %s cannot be pinned to %q.", name, version), ToneBad)
		return false, nil
	}
	if why := h.pinnedBy(name); why != "" {
		r.Line(why, ToneBad)
		return false, nil
	}
	l := h.lock()
	before, hadPin := l.user[name]
	// On Termux, an empty version re-pins to the current Termux repository version.
	phone, asked := p.termux(CurrentTarget()), version
	if version == "" && !phone {
		if !hadPin {
			r.Line(fmt.Sprintf("%s is already pinned to the default version %s.", name, p.Pin.Version), ToneGood)
			return true, nil
		}
		l.reset(name, p.Pin)
		version = p.Pin.Version
	} else {
		pinned := func(cfg *config.Config) (map[string]Archives, error) { return h.pinVersion(ctx, cfg, p, version, r) }
		// On Termux, pin to the repository version. The dependency closure is resolved during install.
		if target := CurrentTarget(); phone {
			pinned = func(cfg *config.Config) (map[string]Archives, error) {
				served, err := h.pinTermux(cfg, p, version, target)
				if err != nil {
					return nil, err
				}
				version = served
				return map[string]Archives{}, nil
			}
		}
		artifacts, err := remembering(ctx, cfg, pinned)
		r.Status("")
		if err != nil {
			r.Line(fmt.Sprintf("Could not pin %s. %s", strings.TrimSpace(name+" "+version), sentenceAbout(err.Error(), name)), ToneBad)
			receiptOf(ctx).step(name, false, err.Error(), "")
			return false, nil
		}
		l.set(name, version, artifacts)
	}
	if err := l.save(); err != nil {
		return false, err
	}
	if phone && asked == "" {
		r.Line(fmt.Sprintf("%s pinned to Termux repository version %s.", name, version), ToneGood)
	} else {
		r.Line(fmt.Sprintf("Pinned %s to %s.", name, version), ToneGood)
	}
	receiptOf(ctx).step(name, true, version, "")
	if name == Python {
		if worked, err := h.reconcile(ctx, cfg, r); err != nil || !worked {
			if hadPin {
				l.set(name, before.Version, before.Artifacts)
			} else {
				l.reset(name, p.Pin)
			}
			if serr := l.save(); serr != nil {
				return false, serr
			}
			r.Line("Restored Python pin to "+l.pins[name].Version+".", ToneWarn)
			return false, err
		}
	}
	installed, err := h.installed(p, true)
	if err != nil || installed == nil {
		return true, err
	}
	_, failures, err := h.installNames(ctx, cfg, []string{name}, r)
	return failures == 0, err
}

// resetSet restores a re-resolved Python set to its default built-in pins and reinstalls it if currently installed.
func (h *Packages) resetSet(ctx context.Context, cfg *config.Config, e *Extra, version string, r Reporter) (bool, error) {
	if version != "" {
		r.Line(e.Title+" is a Python package set and cannot be pinned to a specific version. /programs update "+e.Name+
			" moves it to newer compatible packages.", ToneBad)
		return false, nil
	}
	reset, err := h.resetExtra(ctx, e.Name)
	if err != nil {
		return false, err
	}
	if !reset {
		r.Line(e.Title+" already uses default pins.", ToneGood)
		return true, nil
	}
	r.Line("Restored "+e.Title+" to default pins.", ToneGood)
	receiptOf(ctx).step(e.Title, true, "Restored to default pins", "")
	standing, err := h.extraStanding(e, CurrentTarget())
	if err != nil || !standing.installed() {
		return err == nil, err
	}
	if _, err := h.ProvisionExtra(ctx, cfg, e.Name, r); err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, e.Title, err)
		return false, nil
	}
	r.Line("Reinstalled "+e.Title+".", ToneGood)
	return true, nil
}

// reconcile ensures Python sets match the pinned Python minor version, clearing overrides or re-resolving as needed.
func (h *Packages) reconcile(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	short, _, err := pinnedPython(h.lock())
	if err != nil {
		return false, err
	}
	fits := func(e *Extra) bool { return e.Python == "" || e.Python == short }
	inForce := true
	for _, name := range h.extraNames() {
		if e, _ := h.extra(name); !fits(e) {
			inForce = false
		}
	}
	if inForce {
		return true, nil
	}
	_, declared := h.index()
	built := true
	for _, e := range declared {
		if !fits(e) {
			built = false
		}
	}
	if built {
		path := h.extrasPath()
		release, err := lockDocument(ctx, path)
		if err != nil {
			return false, err
		}
		err = os.Remove(path)
		release()
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		r.Line("Python features restored to default pins for Python "+short+".", ToneGood)
		return true, nil
	}
	r.Line("Re-resolving Python packages for Python "+short+"...", ToneStep)
	if _, err := h.relock(ctx, cfg, nil, r); err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, "Python "+short, err)
		return false, nil
	}
	return true, nil
}

// Failed formats user-facing install or permission errors from package operations.
func (h *Packages) Failed(err error) (string, bool) {
	if ie, ok := errors.AsType[*InstallError](err); ok {
		return ie.Error(), true
	}
	if pe, ok := errors.AsType[*fs.PathError](err); ok && errors.Is(err, fs.ErrPermission) {
		denied := fsx.Resolved(pe.Path)
		if fsx.Within(denied, fsx.Resolved(h.stateDir())) || fsx.Within(denied, fsx.Resolved(h.storeRoot())) {
			return fmt.Sprintf("No write access to %s (icebath program store). Run icebath from the account that installed it or grant write permissions.", denied), true
		}
	}
	return "", false
}
