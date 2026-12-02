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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What an install installs: programs and Python sets by name, else the programs icebath needs and those it installs by default
type InstallArgs struct {
	Names []string
}

// Installs programs and Python sets by name for the profile of the settings, or with none the programs icebath needs and the defaults the
// profile did not remove; the profile uses what installed from then on. Whether every one installed
func (h *Packages) Install(ctx context.Context, cfg *config.Config, a InstallArgs, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindInstall, a.Names)
	ok, err := h.install(ctx, cfg, a, reporter(r))
	h.finish(cfg, receipt, ok && err == nil)
	return ok, err
}

func (h *Packages) install(ctx context.Context, cfg *config.Config, a InstallArgs, r Reporter) (bool, error) {
	keepings, asked := h.keepingsIn(cfg, strs.Unique(a.Names))
	for _, k := range keepings {
		r.Line(k.Title+" is on this computer already, and the feature that keeps it downloads it again whenever it is removed.", ToneDim)
	}
	if len(keepings) > 0 && len(asked) == 0 {
		return true, nil
	}
	names, sets, unknown := h.split(asked)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("No feature of icebath needs a program called %s. Pick one in /programs.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	bare := len(a.Names) == 0
	l := h.lock()
	if bare {
		var err error
		if names, err = h.required(l.names()); err != nil {
			return false, err
		}
	}
	installed, failures, err := h.installNames(ctx, cfg, names, r)
	if err != nil {
		return false, err
	}
	ok := failures == 0
	if bare && ok {
		if problems := h.drift(); len(problems) > 0 {
			verb, them := "are", "they are"
			if len(problems) == 1 {
				verb, them = "is", "it is"
			}
			r.Line(fmt.Sprintf("%s %s still missing or out of date, so %s not on your PATH. Choose Check in /programs.", strs.And(problems), verb, them),
				ToneBad)
			ok = false
		}
	}
	for _, name := range sets {
		e, _ := h.extra(name)
		r.Line("Installing "+e.Title+"…", ToneStep)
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
		if err := h.installDefaults(ctx, cfg, h.defaults(l.names(), c.removed), r); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// Names sorted into packages, Python sets and names that are neither, an old default's name read as the package that replaced it
func (h *Packages) split(names []string) (packages, sets, unknown []string) {
	for _, name := range names {
		if p, err := h.Package(canonicalDefault(name)); err == nil {
			packages = append(packages, p.Name)
		} else if e, ok := h.extra(name); ok {
			sets = append(sets, e.Name)
		} else {
			unknown = append(unknown, name)
		}
	}
	return packages, sets, unknown
}

// Installs each name under one hold of the store's lock, then readies those a feature readies once they install; the names that installed
// and the count that failed
func (h *Packages) installNames(ctx context.Context, cfg *config.Config, names []string, r Reporter) ([]string, int, error) {
	op := &operation{store: h.store(), checked: map[string]bool{}}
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
			err = Failure(name, err.Error(), "Pick a program in /programs.")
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
				r.Line(fmt.Sprintf("%s installed, but it is not ready yet. %s", name, strs.Full(err.Error())), ToneBad)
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

// Installs the optional defaults one at a time, a failure warning without failing the install
func (h *Packages) installDefaults(ctx context.Context, cfg *config.Config, names []string, r Reporter) error {
	for _, name := range names {
		_, failures, err := h.installNames(ctx, cfg, []string{name}, r)
		if err != nil {
			return err
		}
		if failures != 0 {
			message := fmt.Sprintf("%s is optional and was not installed. What needs it stays unavailable until it is installed in /programs.", name)
			r.Line(message, ToneWarn)
			receiptOf(ctx).warn(message)
		}
	}
	return nil
}

// Required packages not installed at their pins, never installing
func (h *Packages) drift() []string {
	l := h.lock()
	target := CurrentTarget()
	var problems []string
	for _, name := range l.names() {
		p, err := h.Package(name)
		if err != nil || p.Optional || p.Internal || p.Missing(target) != "" {
			continue
		}
		if loc, err := h.located(p, l, target, locating{}); err == nil && loc == nil {
			problems = append(problems, name)
		}
	}
	return problems
}

// Removes programs and Python sets from the profile of the settings: the profile stops using each, its installs skipping a default it
// removed until it installs it again by name, and what no other profile uses is deleted from this computer; whether every one was removed
func (h *Packages) Remove(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindRemove, names)
	ok, err := h.remove(ctx, cfg, strs.Unique(names), reporter(r))
	h.finish(cfg, receipt, ok && err == nil)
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
		r.Line(fmt.Sprintf("No feature of icebath needs a program called %s.", strs.Or(unknown)), ToneBad)
		return false, nil
	}
	// A program the image pins stays as the image has it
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
			r.Line(e.Title+" is not installed.", ToneDim)
			receiptOf(ctx).step(e.Title, true, "Removed", "")
			continue
		}
		if h.usedElsewhere(profile, e.Name) {
			r.Line("Other profiles use "+e.Title+", so it stays on this computer.", ToneGood)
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
		case p.Internal || !p.Optional:
			r.Line(fmt.Sprintf("icebath needs %s, so it stays.", name), ToneBad)
			ok = false
			continue
		case len(program.NeededBy) > 0:
			verb := "needs"
			if len(program.NeededBy) > 1 {
				verb = "need"
			}
			r.Line(fmt.Sprintf("%s %s %s, so it stays.", strs.And(program.NeededBy), verb, name), ToneBad)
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
			if err := h.removePackage(p, r); err != nil {
				return false, err
			}
		}
		switch {
		case was && kept && p.Default:
			r.Line("Other profiles use "+name+", so it stays on this computer. Installs of this profile skip it.", ToneGood)
		case was && kept:
			r.Line("Other profiles use "+name+", so it stays on this computer.", ToneGood)
		case was && p.Default:
			r.Line("Removed "+name+". Installs of this profile skip it until you install it again.", ToneGood)
		case was:
			r.Line("Removed "+name+".", ToneGood)
		case p.Default:
			r.Line(name+" is not installed. Installs of this profile skip it from now on.", ToneGood)
		default:
			r.Line(name+" is not installed.", ToneDim)
		}
		detail := "Removed"
		if was && kept {
			detail = "Kept for other profiles"
		}
		receiptOf(ctx).step(name, true, detail, "")
	}
	return ok, nil
}

// Forgets a package's install under the store's lock and deletes its entry, set aside for later when something still holds it
func (h *Packages) removePackage(p *Package, r Reporter) error {
	s := h.store()
	release, err := s.lock(r)
	if err != nil {
		return err
	}
	defer release()
	f, err := readFacts(s.root, true)
	if err != nil {
		return err
	}
	got, ok := f.get(p.Name)
	if err := f.forget(func(name string) bool { return name != p.Name }); err != nil {
		return err
	}
	if ok && got.Entry != "" && !f.entries()[got.Entry] {
		s.discard(got.Entry)
	}
	return nil
}

// Variables the installed packages of the names give their programs, every package's when none are named, never this process's
func (h *Packages) Env(names []string) map[string]string {
	if len(names) == 0 {
		names = h.lock().names()
	}
	return h.EnvFor(names, map[string]string{})
}

// Checks the programs and Python sets of the names, else every installed one, installing again what lost its files, fails its checks, changed
// since it installed or stands at another version than its pin; with no names it also builds again the Python environments of the profile's
// features that no longer run and deletes damaged Python downloads. Whether everything checked works now
func (h *Packages) Check(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindCheck, names)
	ok, err := h.check(ctx, cfg, strs.Unique(names), reporter(r))
	h.finish(cfg, receipt, ok && err == nil)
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
		r.Line(fmt.Sprintf("No feature of icebath needs a program called %s.", strs.Or(unknown)), ToneBad)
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
				r.Line(fmt.Sprintf("%s can't be installed on this computer: %s", name, strs.Full(p.Missing(target))), ToneWarn)
			}
			continue
		case Absent:
			if !every || !p.Optional && !p.Internal {
				r.Line(name+" is not installed. Choose Install in /programs to install it.", ToneWarn)
				receiptOf(ctx).step(name, false, "Not installed", "")
				ok = false
			}
			continue
		case Broken:
			why = "lost its files"
		case Outdated:
			why = "is installed at another version than its pin"
		case Current:
			got, _ := f.get(name)
			entry := s.entry(got.Entry)
			if reason := h.verify(p, entry, target); reason != "" {
				why = "did not pass its check. " + sentenceAbout(reason, name)
				break
			}
			if got.Digest != "" {
				digest, err := treeDigest(entry)
				if err != nil {
					return false, err
				}
				if digest != got.Digest {
					why = "changed since it installed"
					break
				}
			}
			if !p.Internal || !every {
				r.Line(name+" "+got.Version+" works.", ToneGood)
				receiptOf(ctx).step(name, true, "Works", "")
			}
			continue
		}
		r.Line(fmt.Sprintf("%s %s, so it installs again.", name, strings.TrimSuffix(why, ".")), ToneWarn)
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
			r.Line(state.Title+" works.", ToneGood)
			receiptOf(ctx).step(state.Title, true, "Works", "")
			continue
		case Outdated:
			r.Line(state.Title+" was installed with older versions than icebath pins now, so it installs again.", ToneWarn)
		case Broken:
			r.Line(state.Title+" no longer runs, so it installs again.", ToneWarn)
		case Unsupported:
			if !every {
				r.Line(fmt.Sprintf("%s can't be installed on this computer: %s", state.Title, strs.Full(state.Unsupported)), ToneWarn)
			}
			continue
		default:
			if !every {
				r.Line(state.Title+" is not installed. Choose Install in /programs to install it.", ToneWarn)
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
		r.Line("Installed "+state.Title+" again.", ToneGood)
		receiptOf(ctx).step(state.Title, true, "Installed again", "")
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

// Builds again from the requirements they were built with the side environments of the profile's features that no longer run; whether each
// did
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
		r.Line("The Python environment "+env.name+" no longer runs, so it is built again.", ToneWarn)
		if err := os.Remove(filepath.Join(env.root, "active.json")); err != nil {
			return false, err
		}
		_, err := h.environmentAt(ctx, cfg, env.root, EnvironmentOptions{Name: env.name, Requirements: env.requirements(), Explicit: true, Report: r})
		if err != nil {
			_, known := errors.AsType[*InstallError](err)
			if _, refused := errors.AsType[invalid](err); !known && !refused {
				return false, err
			}
			failed(ctx, r, env.name, err)
			ok = false
			continue
		}
		r.Line("Built "+env.name+" again.", ToneGood)
		receiptOf(ctx).step(env.name, true, "Built again", "")
	}
	return ok, nil
}

// Deletes the damaged downloads an interrupted Python install left, through uv when it is installed; whether none is left
func (h *Packages) clearCache(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	cache := h.uvCache()
	corrupt := slices.Sorted(maps.Keys(corruptCached(cache)))
	if len(corrupt) == 0 {
		return true, nil
	}
	r.Line(fmt.Sprintf("The downloaded copies of %s are damaged, so they are deleted.", strs.And(corrupt)), ToneWarn)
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
	} else if err := removeCorrupt(cache, corrupt); err != nil {
		return false, err
	}
	if left := slices.Sorted(maps.Keys(corruptCached(cache))); len(left) > 0 {
		r.Line(fmt.Sprintf("The downloaded copies of %s are still damaged. Stop the other installs of icebath, then choose Check again.", strs.And(left)),
			ToneBad)
		receiptOf(ctx).step("Python downloads", false, "Still damaged: "+strs.And(left), "")
		return false, nil
	}
	r.Line("Deleted the damaged downloads. They download again when next needed.", ToneGood)
	receiptOf(ctx).step("Python downloads", true, "Deleted the damaged ones", "")
	return true, nil
}

// One Python environment the package manager recorded: a Python set, or a side environment of a feature of the profile
type recorded struct {
	name   string
	root   string
	record selection
	extra  bool
}

// Requirements a side environment was built from
func (e recorded) requirements() []string {
	var out []string
	if listed, ok := e.record["requirements"].([]any); ok {
		for _, req := range listed {
			out = append(out, fmt.Sprint(req))
		}
	}
	return out
}

// Every recorded Python environment the profile runs: the Python sets of this computer, then the side environments of the profile's features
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

// Removes store entries, archives and partials nothing refers to, and generations superseded a day ago or more of the Python sets and of the
// side environments of the profile's features; whether it worked
func (h *Packages) Clean(ctx context.Context, cfg *config.Config, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindClean, nil)
	err := h.clean(ctx, cfg, reporter(r))
	h.finish(cfg, receipt, err == nil)
	return err == nil, err
}

func (h *Packages) clean(ctx context.Context, cfg *config.Config, r Reporter) error {
	s := h.store()
	removed, kept := 0, 0
	if fsx.IsDir(s.root) || fsx.IsDir(s.partials) {
		release, err := s.lock(r)
		if err != nil {
			return err
		}
		f, err := readFacts(s.root, false)
		if err == nil {
			err = f.forget(func(name string) bool {
				_, declared := h.Package(name)
				_, gone := retired[name]
				return declared == nil && !gone
			})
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
			r.Status("Deleting " + name + "…")
			_ = removeTree(s.entry(name))
			removed++
		}
		// The indexes of Termux's repository a closure was planned from go once no program of the store comes from it
		if fsx.IsDir(h.termuxCache()) && !h.termuxInstalled() {
			r.Status("Deleting the indexes of Termux's repository…")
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
			n, err := collectGenerations(filepath.Join(dir, root.Name()), 24*time.Hour)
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
	return nil
}

// Removes the generations of a root that are not selected and were made longer ago than minAge, under the root's lock
func collectGenerations(root string, minAge time.Duration) (int, error) {
	if !fsx.IsDir(root) {
		return 0, nil
	}
	release, err := fsx.Lock(context.Background(), filepath.Join(root, installLock), 10*time.Second)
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
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !generationName.MatchString(entry.Name()) ||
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

// What an update would move one package to
type Newer struct {
	Name string
	// Version pinned now, empty when none is, and the newest upstream offers
	Pinned, Newest string
	// Upstream rebuilt the version pinned, so it stays and takes the newer downloads
	Rebuilt bool
	// Why its newest version could not be found, empty when it was
	Failure string
}

// What an update would do, changing nothing
type Plan struct {
	// Packages that would move, and those whose newest version could not be found
	Packages []Newer
	// Python sets an update installs again, as a person calls them: those named, worked out again for the newest packages they allow, else
	// those built with older versions than icebath pins now
	Sets []string
	// Python packages the profile's features installed in environments of their own, moved to the newest their requirements allow
	Environments []string
	// Node packages the profile's features installed, updated in the folders they are in
	Node []string
}

// Looks up what an update of the names would do, changing nothing; with no names every package a person can update and the Python and Node
// packages the profile's features installed. The lookups upstream stop with the context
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
	return plan, nil
}

// Name a requirement asks for, without its versions, extras or markers
var requirementHead = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*`)

func requirementName(requirement string) string {
	return requirementHead.FindString(strings.TrimSpace(requirement))
}

// Node packages of the folders the profile's features installed them in with the package manager's npm, sorted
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

// What upstream offers for each package of the names, every package a person can update when none are named, each looked up for this
// computer, whose pins are its own: a platform it is not neither slows the lookup nor holds an update back. The lookups run side by side
// under the context, and stop with it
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
				decided[i] = &decision{name: name, locked: locked, style: p.style(), failure: "There is no build of it for this computer: " + reason}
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

// Most lookups of newest versions upstream that run at once
const lookingUp = 8

// One package whose newest version an update looks up: its place among the names, its pin and the archives of that pin on this computer
type lookup struct {
	at     int
	p      *Package
	locked *string
	pinned Archives
}

// Looks up the newest version of each package side by side, at most lookingUp at once, each decision put at the place of its package among
// those decided, a lookup that failed deciding nothing but why, a Termux package on a phone looked up in Termux's repository; the status
// names the first package whose lookup is still under way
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
			r.Status("Looking up the newest version of " + lookups[first].p.Name + "…")
		}
	}
	tell()
	for range lookups {
		finished[<-done] = true
		tell()
	}
	return decided
}

// Moves the packages of the names to the newest versions upstream offers and installs them, and works the Python sets of the names out again
// for the newest packages they allow; with no names every package a person can update, then the Python sets built with older versions than
// icebath pins now, the Python environments and the Node packages the profile's features installed. Whether all of it worked
func (h *Packages) Update(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindUpdate, names)
	ok, err := h.update(ctx, cfg, strs.Unique(names), reporter(r))
	h.finish(cfg, receipt, ok && err == nil)
	return ok, err
}

func (h *Packages) update(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	programs, sets, unknown := h.split(names)
	if len(unknown) > 0 {
		r.Line(fmt.Sprintf("No feature of icebath needs a program called %s.", strs.Or(unknown)), ToneBad)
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
				// A program the image pins keeps the version it was built with
				r.Line(h.pinnedBy(d.name), ToneDim)
				receiptOf(ctx).step(d.name, true, "Pinned by the image", "")
			case d.failure != "":
				r.Line(fmt.Sprintf("The newest version of %s could not be found. %s", d.name, sentenceAbout(d.failure, d.name)), ToneBad)
				receiptOf(ctx).step(d.name, false, d.failure, "")
				ok = false
			case d.changed():
				changed = append(changed, d)
			}
		}
		pinned, err := h.applyPins(ctx, cfg, changed, l, r)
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

// Pins every changed package, one failing pin said without holding back the rest, then installs what was pinned; whether all of it worked
func (h *Packages) applyPins(ctx context.Context, cfg *config.Config, changed []*decision, l *lockfile, r Reporter) (bool, error) {
	if len(changed) == 0 {
		r.Line("Every program is up to date.", ToneGood)
		return true, nil
	}
	ok := true
	var pinned []string
	for _, d := range changed {
		p, err := h.Package(d.name)
		if err != nil {
			return false, err
		}
		artifacts, err := pinArtifacts(ctx, cfg, p, d, l.pins[d.name].For(CurrentTarget()), r)
		if err != nil {
			detail := err.Error()
			if he, ok := errors.AsType[*HTTPError](err); ok && he.URL != "" {
				detail = fmt.Sprintf("%s, from %s", err, he.URL)
			}
			r.Line(fmt.Sprintf("%s could not move to %s. %s", d.name, *d.version, sentenceAbout(detail, d.name)), ToneBad)
			receiptOf(ctx).step(d.name, false, detail, "")
			ok = false
			continue
		}
		l.set(d.name, *d.version, artifacts)
		pinned = append(pinned, d.name)
		if d.locked != nil && *d.locked != "" && *d.locked != *d.version {
			r.Line(fmt.Sprintf("%s moves from %s to %s.", d.name, *d.locked, *d.version), ToneStep)
		} else {
			r.Line(fmt.Sprintf("%s takes the newest downloads of %s.", d.name, *d.version), ToneStep)
		}
	}
	r.Status("")
	if len(pinned) == 0 {
		return false, nil
	}
	if err := l.save(); err != nil {
		return false, err
	}
	_, failures, err := h.installNames(ctx, cfg, pinned, r)
	if err != nil {
		return false, err
	}
	return ok && failures == 0, nil
}

// Works the Python sets of the names out again for the newest packages they allow, then installs again those installed whose packages
// moved; whether all of it worked
func (h *Packages) updateSets(ctx context.Context, cfg *config.Config, names []string, r Reporter) (bool, error) {
	var titles []string
	for _, name := range names {
		e, _ := h.extra(name)
		titles = append(titles, e.Title)
	}
	r.Line("Looking for newer Python packages of "+strs.And(titles)+"…", ToneStep)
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
			r.Line(e.Title+" takes the newer packages once it is installed.", ToneGood)
			receiptOf(ctx).step(e.Title, true, "Worked out again", "")
			continue
		}
		r.Line("Installing "+e.Title+" with the newer packages…", ToneStep)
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

// Installs again the Python sets built with older versions than icebath pins now or no longer running, and moves the side environments of the
// profile's features to the newest packages their requirements allow; whether each did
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
		r.Line("Installing "+state.Title+" again with the versions icebath pins now…", ToneStep)
		if _, err := h.ProvisionExtra(ctx, cfg, state.Name, r); err != nil {
			if _, known := errors.AsType[*InstallError](err); !known {
				return false, err
			}
			failed(ctx, r, state.Title, err)
			ok = false
			continue
		}
		r.Line("Installed "+state.Title+" again.", ToneGood)
		receiptOf(ctx).step(state.Title, true, "Installed again", "")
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
		r.Line("Moving "+env.name+" to the newest packages its requirements allow…", ToneStep)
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

// Builds a side environment again with every pin moved to the newest its requirements allow, selecting it once it checks out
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

// Updates the Node packages of every folder the profile's features installed them in with the package manager's npm and Node; whether each
// did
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
		r.Line("npm or Node is not installed, so the Node packages stay as they are. Install them in /programs.", ToneBad)
		receiptOf(ctx).step("Node packages", false, "npm or Node is not installed", "")
		return false
	}
	runner.Env = npmEnv(filepath.Join(h.storeRoot(), ".npm-cache"), runner.Env)
	ok := true
	for _, tree := range trees {
		r.Status("Updating the Node packages in " + tree + "…")
		if failure := npmRun(ctx, runner, npm, tree, h.logsDir(cfg), "update"); failure != nil {
			failed(ctx, r, tree, failure)
			ok = false
			continue
		}
		r.Line("Updated the Node packages in "+tree+".", ToneGood)
		receiptOf(ctx).step(tree, true, "Updated", "")
	}
	r.Status("")
	return ok
}

// Pins a package to a version on this computer, whose pins are its own, and installs that version when the package is installed, or with
// no version puts back the version this build pins, on a phone the build Termux's repository serves; for a Python set worked out again for
// newer packages, no version puts back the packages
// this build pins. Pinning Python works the Python sets out again for its version, the pin put back when they can't be. Every profile of
// this computer runs the version pinned, as they share the one copy of each program. Whether all of it worked
func (h *Packages) Pin(ctx context.Context, cfg *config.Config, name, version string, r Reporter) (bool, error) {
	defer h.forgetPrograms()
	ctx, receipt := beginReceipt(ctx, KindPin, []string{name})
	ok, err := h.pin(ctx, cfg, name, strings.TrimSpace(version), reporter(r))
	h.finish(cfg, receipt, ok && err == nil)
	return ok, err
}

func (h *Packages) pin(ctx context.Context, cfg *config.Config, name, version string, r Reporter) (bool, error) {
	p, err := h.Package(canonicalDefault(name))
	if err != nil {
		if e, ok := h.extra(name); ok {
			return h.resetSet(ctx, cfg, e, version, r)
		}
		r.Line(fmt.Sprintf("No feature of icebath needs a program called %s.", name), ToneBad)
		return false, nil
	}
	name = p.Name
	if p.Internal {
		r.Line(name+" is a tool icebath uses itself, so it keeps the version this build pins.", ToneBad)
		return false, nil
	}
	if why := h.pinnedBy(name); why != "" {
		r.Line(why, ToneBad)
		return false, nil
	}
	l := h.lock()
	before, hadPin := l.user[name]
	// A phone installs the build Termux's repository serves, which no declaration pins: with no version it is pinned to that build again
	phone, asked := p.termux(CurrentTarget()), version
	if version == "" && !phone {
		if !hadPin {
			r.Line(fmt.Sprintf("%s already uses version %s, which this build pins.", name, p.Pin.Version), ToneGood)
			return true, nil
		}
		l.reset(name, p.Pin)
		version = p.Pin.Version
	} else {
		pinned := func(cfg *config.Config) (map[string]Archives, error) { return h.pinVersion(ctx, cfg, p, version, r) }
		// A phone pins the build Termux's repository serves, named whole or by its upstream version; its install plans the closure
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
			r.Line(fmt.Sprintf("%s could not be pinned. %s", strings.TrimSpace(name+" "+version), sentenceAbout(err.Error(), name)), ToneBad)
			receiptOf(ctx).step(name, false, err.Error(), "")
			return false, nil
		}
		l.set(name, version, artifacts)
	}
	if err := l.save(); err != nil {
		return false, err
	}
	if phone && asked == "" {
		r.Line(fmt.Sprintf("%s follows the build Termux's repository serves, %s.", name, version), ToneGood)
	} else {
		r.Line(fmt.Sprintf("%s is pinned at %s.", name, version), ToneGood)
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
			r.Line("Python is pinned at "+l.pins[name].Version+" again.", ToneWarn)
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

// Puts back the packages this build pins for a Python set worked out again for newer ones, installing it again when it is installed; a set
// takes no version of its own
func (h *Packages) resetSet(ctx context.Context, cfg *config.Config, e *Extra, version string, r Reporter) (bool, error) {
	if version != "" {
		r.Line(e.Title+" is a set of Python packages, so it has no version to pin. Update moves it to the newest packages it allows.", ToneBad)
		return false, nil
	}
	reset, err := h.resetExtra(e.Name)
	if err != nil {
		return false, err
	}
	if !reset {
		r.Line(e.Title+" already uses the packages this build pins.", ToneGood)
		return true, nil
	}
	r.Line(e.Title+" uses the packages this build pins again.", ToneGood)
	receiptOf(ctx).step(e.Title, true, "Put back", "")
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
	r.Line("Installed "+e.Title+" again.", ToneGood)
	return true, nil
}

// Works the Python sets out again when they were worked out for another minor version than the pinned Python: on the version this build's sets
// are for, the person's own resolution is dropped, else every set is resolved again; whether the sets fit the pinned Python now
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
		release, err := lockDocument(path)
		if err != nil {
			return false, err
		}
		err = os.Remove(path)
		release()
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		r.Line("The features that run on Python use the versions this build pins for Python "+short+".", ToneGood)
		return true, nil
	}
	r.Line("Working out the Python packages of the features again for Python "+short+"…", ToneStep)
	if _, err := h.relock(ctx, cfg, nil, r); err != nil {
		if _, known := errors.AsType[*InstallError](err); !known {
			return false, err
		}
		failed(ctx, r, "Python "+short, err)
		return false, nil
	}
	return true, nil
}

// Message of a failure that left an operation: an install failure, or the state folder this user cannot write
func (h *Packages) Failed(err error) (string, bool) {
	if ie, ok := errors.AsType[*InstallError](err); ok {
		return ie.Error(), true
	}
	if pe, ok := errors.AsType[*fs.PathError](err); ok && errors.Is(err, fs.ErrPermission) {
		denied := fsx.Resolved(pe.Path)
		if fsx.Within(denied, fsx.Resolved(h.stateDir())) || fsx.Within(denied, fsx.Resolved(h.storeRoot())) {
			return fmt.Sprintf("You cannot write to %s, where icebath keeps the programs it downloads. Run icebath as the user who installed it, or "+
				"give yourself write access.", denied), true
		}
	}
	return "", false
}
