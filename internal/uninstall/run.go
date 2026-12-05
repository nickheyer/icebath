package uninstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Outcome is what happened to one item in an uninstall.
type Outcome string

const (
	Stopped Outcome = "stopped"
	Removed Outcome = "removed"
	// Later means the item is removed after icebath closes, by the cleanup the uninstall starts.
	Later  Outcome = "later"
	Kept   Outcome = "kept"
	Failed Outcome = "failed"
)

// Done reports what happened to one item.
type Done struct {
	Title, Where, Profile string
	Outcome               Outcome
	// Why is one sentence: why the item stays, why it could not be removed, or why it is removed later.
	Why string
}

// Step is one report an uninstall sends while it runs: the step it starts, or what happened to one item.
type Step struct {
	Doing string
	Done  *Done
}

// Account reports what an uninstall did: every planned item with its outcome.
type Account struct {
	Scope Scope
	Done  []Done
	// Later is the log file the cleanup after icebath closes writes to. It is empty when no cleanup waits.
	Later string
	// Ends is true when this process ends after sending the account, because the program or every profile's data was removed and the
	// window that asked runs in another process.
	Ends bool
	// Notes are the registrants' notes for the user, such as how to install icebath again.
	Notes []string
}

// Reasons attached to outcomes.
const (
	heldWhy    = "Windows keeps it locked while icebath runs."
	goneWhy    = "It was already removed."
	stoppedWhy = "It had already stopped."
	cutWhy     = "The uninstall ended before removing it."
)

// Run stops and removes what the scope removes, after the user typed the confirmation word, the computer's name. It runs only the plan the
// asking window reviewed for this scope, and refuses when what it would remove changed since then. It reports each step as it goes. One
// uninstall runs at a time, and a started uninstall runs to its end even when nobody listens.
func (u *Uninstall) Run(ctx context.Context, scope Scope, confirm string, told func(Step)) (Account, error) {
	u.mu.Lock()
	if u.running {
		u.mu.Unlock()
		return Account{}, Refused("The uninstall did not start because another uninstall is running. Wait for it to finish.")
	}
	u.running = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.running = false
		u.mu.Unlock()
	}()
	// The confirmation is checked before anything is read, so a wrong one starts nothing at all.
	if word := confirmWord(computer()); !confirmed(confirm, word) {
		return Account{}, Refused(fmt.Sprintf("The uninstall did not start because the typed name does not match. Type %s to confirm.", word))
	}
	plan, err := u.Plan(ctx, scope)
	if err != nil {
		return Account{}, err
	}
	asker := AskerOf(ctx)
	reviewed, ok := u.reviewed(asker.Window, plan.Scope)
	if !ok {
		return Account{}, Refused("The uninstall did not start because this plan was not reviewed. Review the plan, then confirm again.")
	}
	why, vanished := changed(reviewed, plan)
	if why != "" {
		return Account{}, Refused("The uninstall did not start because " + why + ". Review the plan again.")
	}
	if !plan.Removes() && len(vanished) == 0 {
		return Account{}, Refused("The uninstall did not start because there is nothing to remove.")
	}
	u.forget(asker.Window)
	r := &run{u: u, plan: plan, vanished: vanished, told: told, asker: asker, at: time.Now()}
	return r.do(context.WithoutCancel(ctx)), nil
}

// run is one uninstall in progress.
type run struct {
	u    *Uninstall
	plan Plan
	// vanished lists the reviewed items that would go but are no longer on the computer.
	vanished []Item
	told     func(Step)
	asker    Asker
	at       time.Time

	account Account
	// left lists what should have been removed and was not, for the record.
	left []Left
	// later lists the paths the cleanup removes after icebath closes, and prune the folders it removes then when they are empty.
	later, prune []string
	// pending lists the outcomes that wait for the cleanup to start.
	pending []Done
	// files queues items for the file phase, which removes their paths after every running item stopped and every feature removal ran.
	files []queued
}

// queued is an item waiting for the file phase, with the outcome it gets when its paths are removed.
type queued struct {
	it      Item
	outcome Outcome
}

func (r *run) doing(text string) {
	if r.told != nil {
		r.told(Step{Doing: text})
	}
}

// done adds the outcome to the account and reports it.
func (r *run) done(done Done) {
	r.account.Done = append(r.account.Done, done)
	if r.told != nil {
		r.told(Step{Done: &done})
	}
}

// settle records the item's one outcome. When the item was not removed, the record keeps its paths.
func (r *run) settle(it Item, outcome Outcome, why string) {
	done := Done{Title: it.Title, Where: it.Where, Profile: it.Profile, Outcome: outcome, Why: why}
	switch outcome {
	case Failed, Later:
		r.left = append(r.left, Left{Title: it.Title, Where: it.Where, Profile: it.Profile, Why: why, Paths: it.Paths, Later: outcome == Later})
	}
	if outcome == Later {
		r.pending = append(r.pending, done)
		return
	}
	r.done(done)
}

// sentence returns the error as a sentence the user reads.
func sentence(err error) string {
	return strs.Full(err.Error())
}

// do runs the uninstall in four phases, so nothing is removed while something still runs and nothing a removal needs is removed before
// it: it stops every running item, runs every feature's own removal, removes profile data, and then removes files and folders.
func (r *run) do(ctx context.Context) Account {
	scope := r.plan.Scope
	r.account.Scope = scope
	// The record says the uninstall started until it ends, so the doctor finds an uninstall that was cut short.
	r.recordStart()
	for _, it := range r.vanished {
		if it.Runs {
			r.settle(it, Stopped, stoppedWhy)
		} else {
			r.settle(it, Removed, goneWhy)
		}
	}
	var running, removals []Item
	for _, it := range r.plan.Items {
		switch {
		case !it.Goes || it.folder != "":
		case it.Runs:
			running = append(running, it)
		case it.Remove != nil:
			removals = append(removals, it)
		default:
			r.files = append(r.files, queued{it: it, outcome: Removed})
		}
	}
	if len(running) > 0 {
		r.doing("Stopping " + strs.Count(len(running), "running item"))
		for _, it := range running {
			r.call(ctx, it, Stopped)
		}
	}
	if len(removals) > 0 {
		r.doing("Removing " + strs.Count(len(removals), "item"))
		for _, it := range removals {
			r.call(ctx, it, Removed)
		}
	}
	if scope.data() {
		r.wipe()
	}
	if len(r.files) > 0 {
		paths := 0
		for _, q := range r.files {
			paths += len(q.it.Paths)
		}
		switch {
		case paths == 1:
			r.doing("Removing 1 file or folder")
		case paths > 1:
			r.doing("Removing " + strs.Count(paths, "file") + " and folders")
		}
		for _, q := range r.files {
			r.remove(q.it, q.outcome)
		}
	}
	for _, it := range r.plan.Items {
		if !it.Goes {
			r.done(Done{Title: it.Title, Where: it.Where, Profile: it.Profile, Outcome: Kept, Why: it.Kept})
		}
	}
	r.finishing()
	r.record()
	r.account.Notes = r.u.Registry.told(scope)
	r.account.Ends = (scope.program() || scope.everyone()) && r.asker.Pid != os.Getpid()
	if r.account.Ends {
		r.u.ending()
	}
	return r.account
}

// call runs the item's Remove function, when the item has a Remove function. An item with paths waits for the file phase, and an item
// without paths gets its outcome now.
func (r *run) call(ctx context.Context, it Item, outcome Outcome) {
	if it.Remove != nil {
		if err := guard(ctx, it.Remove); err != nil {
			r.settle(it, Failed, sentence(err))
			return
		}
	}
	if len(it.Paths) > 0 {
		r.files = append(r.files, queued{it: it, outcome: outcome})
		return
	}
	r.settle(it, outcome, "")
}

// guard runs a feature's removal and returns a panic in it as an error, so one feature's failure never stops the rest of the uninstall.
func guard(ctx context.Context, remove func(context.Context) error) (err error) {
	defer func() {
		if caught := recover(); caught != nil {
			err = fmt.Errorf("its removal failed unexpectedly: %v", caught)
		}
	}()
	return remove(ctx)
}

// remove removes the item's paths. A path locked by Windows is left for the cleanup after icebath closes. When the item is marked Again,
// that cleanup removes its paths a second time, because a running icebath can create them again.
func (r *run) remove(it Item, outcome Outcome) {
	why := ""
	var failed []string
	for _, path := range it.Paths {
		switch err := removePath(path); {
		case err == nil:
			r.prune = append(r.prune, prune(path)...)
			if it.Again {
				r.later = append(r.later, path)
				r.prune = append(r.prune, above(path)...)
			}
		case held(err):
			r.later = append(r.later, path)
			r.prune = append(r.prune, above(path)...)
			outcome, why = Later, heldWhy
		default:
			failed = append(failed, sentence(err))
		}
	}
	if len(failed) > 0 {
		r.settle(it, Failed, strings.Join(failed, " "))
		return
	}
	r.settle(it, outcome, why)
}

// folder removes one data folder and settles its item. A folder locked by Windows is left for the cleanup after icebath closes.
func (r *run) folder(it Item, broken string) {
	err := removePath(it.Where)
	switch {
	case err != nil && !held(err):
		r.settle(it, Failed, sentence(err))
	case broken != "":
		r.settle(it, Failed, broken)
	case err != nil:
		r.later = append(r.later, it.Where)
		r.settle(it, Later, heldWhy)
	default:
		if it.Again {
			r.later = append(r.later, it.Where)
		}
		r.settle(it, Removed, "")
	}
}

// wipe removes the selected profiles' data. For all profiles, each feature first removes each profile's data stored elsewhere, then each
// profile folder is removed separately with its own outcome, and then the settings folder. A selected profile is deleted the way a
// profile delete works, which moves its windows to the default profile, and the default profile is emptied and recreated.
func (r *run) wipe() {
	scope := r.plan.Scope
	folders := map[string]Item{}
	var settings Item
	for _, it := range r.plan.Items {
		switch {
		case it.folder == all:
			settings = it
		case it.folder != "":
			folders[it.folder] = it
		}
	}
	if scope.All {
		r.doing("Removing data for every profile")
		broken := map[string]string{}
		for _, name := range r.plan.Profiles {
			if err := r.u.profiles.Registry.Delete(name); err != nil {
				broken[name] = "Its data stored elsewhere could not be removed: " + sentence(err)
			}
			r.u.config.Forget(name)
		}
		for _, name := range r.plan.Profiles {
			r.folder(folders[name], broken[name])
		}
		r.folder(settings, "")
		return
	}
	for _, name := range scope.Profiles {
		r.doing("Removing data for profile " + name)
		it := folders[name]
		if name == profile.Default {
			r.empty(it)
			continue
		}
		done, err := r.u.profiles.Delete(name, profile.Asking{Window: r.asker.Window, Others: true})
		switch {
		case err != nil:
			r.settle(it, Failed, sentence(err))
		case done.Failure != "":
			r.settle(it, Failed, done.Failure)
		case len(done.Failed) > 0:
			r.settle(it, Failed, strings.Join(done.Failed, " "))
		default:
			r.settle(it, Removed, "")
		}
	}
}

// empty empties the default profile, which every icebath needs. Each feature removes the profile's data stored elsewhere, the folder is
// removed and recreated empty, and its settings are read again.
func (r *run) empty(it Item) {
	var errs []error
	if err := r.u.profiles.Registry.Delete(profile.Default); err != nil {
		errs = append(errs, err)
	}
	dir := r.u.profiles.Dir(profile.Default)
	err := removePath(dir)
	r.u.config.Forget(profile.Default)
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		errs = append(errs, mkErr)
	}
	switch {
	case err != nil && held(err):
		r.later = append(r.later, dir)
		r.settle(it, Later, heldWhy)
	case err != nil:
		r.settle(it, Failed, sentence(err))
	case len(errs) > 0:
		r.settle(it, Failed, sentence(errors.Join(errs...)))
	default:
		r.settle(it, Removed, "The default profile was recreated empty.")
	}
}

// finishing starts the cleanup that runs after icebath closes, then reports every outcome that waited for it. When the cleanup cannot
// start, those items are reported as failed and the record notes the failure.
func (r *run) finishing() {
	r.later = slices.DeleteFunc(strs.Unique(r.later), func(path string) bool { return guarded(path) != nil })
	var err error
	if len(r.later) > 0 {
		wait := 0
		if r.asker.Pid > 0 && r.asker.Pid != os.Getpid() {
			wait = r.asker.Pid
		}
		log := finishLog(r.at)
		if err = r.u.finish(finish{paths: r.later, prune: strs.Unique(r.prune), wait: wait, log: log}); err == nil {
			r.account.Later = log
		}
	} else if len(r.pending) > 0 {
		err = errors.New("its path is not allowed")
	}
	for _, done := range r.pending {
		if err != nil {
			done.Outcome, done.Why = Failed, "Its removal after icebath closes could not start: "+sentence(err)
			for i := range r.left {
				if r.left[i].Later && r.left[i].Title == done.Title && r.left[i].Where == done.Where {
					r.left[i].Later, r.left[i].Why = false, done.Why
				}
			}
		}
		r.done(done)
	}
}

// recordStart writes the uninstall record at the start: every item to remove, recorded as left until the uninstall ends and writes the
// record again.
func (r *run) recordStart() {
	record := Record{At: r.at, Mode: r.plan.Scope.Mode}
	for _, it := range r.plan.Items {
		if it.Goes && it.folder != all {
			record.Left = append(record.Left, Left{Title: it.Title, Where: it.Where, Profile: it.Profile, Paths: it.Paths, Why: cutWhy})
		}
	}
	r.u.keep(record)
}

// record writes what the uninstall left behind into the settings folder, or removes the record when nothing was left. It writes nothing
// when the settings folder was removed, so the record never creates that folder again.
func (r *run) record() {
	if !fsx.IsDir(r.u.config.Dir()) {
		return
	}
	r.u.keep(Record{At: r.at, Mode: r.plan.Scope.Mode, Left: r.left, Later: r.account.Later})
}

// ending ends this process a second after the account was sent, so the window that asked receives all of it.
func (u *Uninstall) ending() {
	u.mu.Lock()
	end := u.end
	u.mu.Unlock()
	if end != nil {
		time.AfterFunc(time.Second, end)
	}
}
