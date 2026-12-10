package uninstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Outcome records the result for one uninstall item.
type Outcome string

const (
	Stopped Outcome = "stopped"
	Removed Outcome = "removed"
	// Later means a post-exit helper removes the item after icebath closes.
	Later  Outcome = "later"
	Kept   Outcome = "kept"
	Failed Outcome = "failed"
)

// Done reports the final outcome for one item.
type Done struct {
	Title, Where, Profile string
	Outcome               Outcome
	// Why explains why an item was kept, failed, or deferred.
	Why string
}

// Step reports an uninstall progress update or completed item.
type Step struct {
	Doing string
	Done  *Done
}

// Account summarizes the completed uninstall.
type Account struct {
	Scope Scope
	Done  []Done
	// Later is the post-exit cleanup log path, if scheduled.
	Later string
	// Ends is true when this process exits after sending the summary because the program or all profile data was removed from a remote
	// window.
	Ends bool
	// Notes lists post-uninstall messages from registrants, such as reinstallation instructions.
	Notes []string
}

// Outcome reason strings.
const (
	heldWhy    = "Locked by Windows while icebath is running."
	goneWhy    = "Already removed."
	stoppedWhy = "Already stopped."
	cutWhy     = "Uninstall ended before removing this item."
)

// Run executes a reviewed uninstall plan after verifying the confirmation word. Only one uninstall runs at a time, and execution continues
// to completion even if the caller disconnects.
func (u *Uninstall) Run(ctx context.Context, scope Scope, confirm string, told func(Step)) (Account, error) {
	u.mu.Lock()
	if u.running {
		u.mu.Unlock()
		return Account{}, Refused("Another uninstall is already in progress. Wait for it to finish.")
	}
	u.running = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.running = false
		u.mu.Unlock()
	}()
	// Verify confirmation before reading state.
	if word := confirmWord(computer()); !confirmed(confirm, word) {
		return Account{}, Refused(fmt.Sprintf("Confirmation text does not match. Type %s to confirm.", word))
	}
	plan, err := u.Plan(ctx, scope)
	if err != nil {
		return Account{}, err
	}
	asker := AskerOf(ctx)
	reviewed, ok := u.reviewed(asker.Window, plan.Scope)
	if !ok {
		return Account{}, Refused("This plan has not been reviewed. Review the plan and confirm again.")
	}
	why, vanished := changed(reviewed, plan)
	if why != "" {
		return Account{}, Refused("Cannot start uninstall because " + why + ". Review the plan again.")
	}
	if !plan.Removes() && len(vanished) == 0 {
		return Account{}, Refused("Nothing to remove for this plan.")
	}
	u.forget(asker.Window)
	r := &run{u: u, plan: plan, vanished: vanished, told: told, asker: asker, at: time.Now()}
	return r.do(context.WithoutCancel(ctx)), nil
}

// run tracks an active uninstall execution.
type run struct {
	u    *Uninstall
	plan Plan
	// vanished lists reviewed items that no longer exist on disk.
	vanished []Item
	told     func(Step)
	asker    Asker
	at       time.Time

	account Account
	// left records items that failed or were deferred.
	left []Left
	// later lists paths for post-exit removal; prune lists empty parent directories to prune afterward.
	later, prune []string
	// pending lists items waiting for post-exit cleanup startup.
	pending []Done
	// files queues items for path deletion after running processes stop and feature removals finish.
	files []queued
}

// queued pairs an item with its expected outcome during the file deletion phase.
type queued struct {
	it      Item
	outcome Outcome
}

func (r *run) doing(text string) {
	if r.told != nil {
		r.told(Step{Doing: text})
	}
}

// done appends an item outcome to the summary and emits a step event.
func (r *run) done(done Done) {
	r.account.Done = append(r.account.Done, done)
	if r.told != nil {
		r.told(Step{Done: &done})
	}
}

// settle records an item's outcome and saves failed or deferred items to the record.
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

// sentence formats an error as a capitalized sentence.
func sentence(err error) string {
	return strs.Full(err.Error())
}

// do runs the uninstall in four phases: stop running items, run feature removals, wipe profile data, and delete remaining files.
func (r *run) do(ctx context.Context) Account {
	scope := r.plan.Scope
	r.account.Scope = scope
	// Write the initial record so doctor detects an interrupted uninstall.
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

// call runs an item's Remove callback and queues any paths for the file phase.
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

// guard invokes a feature removal callback and recovers panics as errors.
func guard(ctx context.Context, remove func(context.Context) error) (err error) {
	defer func() {
		if caught := recover(); caught != nil {
			err = fmt.Errorf("removal panicked: %v", caught)
		}
	}()
	return remove(ctx)
}

// remove deletes item paths, deferring Windows-locked paths to post-exit cleanup. Items marked Again are scheduled for a second cleanup pass.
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

// folder removes a data directory and records its outcome, deferring Windows-locked paths.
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

// wipe deletes selected profile data. Deleting all profiles removes external data, profile directories, and the settings directory;
// individual profiles are deleted or emptied (default profile).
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
			if err := r.u.profiles.DeleteData(name); err != nil {
				broken[name] = "Failed to remove external data: " + sentence(err)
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
		if name == DefaultProfile {
			r.empty(it)
			continue
		}
		failure, failed, err := r.u.profiles.Delete(name, r.asker.Window)
		switch {
		case err != nil:
			r.settle(it, Failed, sentence(err))
		case failure != "":
			r.settle(it, Failed, failure)
		case len(failed) > 0:
			r.settle(it, Failed, strings.Join(failed, " "))
		default:
			r.settle(it, Removed, "")
		}
	}
}

// empty clears external data for the default profile, recreates its directory empty, and clears cached config.
func (r *run) empty(it Item) {
	var errs []error
	if err := r.u.profiles.DeleteData(DefaultProfile); err != nil {
		errs = append(errs, err)
	}
	dir := r.u.profiles.Dir(DefaultProfile)
	err := removePath(dir)
	r.u.config.Forget(DefaultProfile)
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
		r.settle(it, Removed, "Recreated default profile empty.")
	}
}

// finishing launches the post-exit cleanup helper for deferred paths and reports pending outcomes.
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
		err = errors.New("path is not allowed")
	}
	for _, done := range r.pending {
		if err != nil {
			done.Outcome, done.Why = Failed, "Failed to start post-exit cleanup: "+sentence(err)
			for i := range r.left {
				if r.left[i].Later && r.left[i].Title == done.Title && r.left[i].Where == done.Where {
					r.left[i].Later, r.left[i].Why = false, done.Why
				}
			}
		}
		r.done(done)
	}
}

// recordStart writes all planned items as interrupted until the uninstall completes.
func (r *run) recordStart() {
	record := Record{At: r.at, Mode: r.plan.Scope.Mode}
	for _, it := range r.plan.Items {
		if it.Goes && it.folder != all {
			record.Left = append(record.Left, Left{Title: it.Title, Where: it.Where, Profile: it.Profile, Paths: it.Paths, Why: cutWhy})
		}
	}
	r.u.keep(record)
}

// record writes remaining leftovers to the settings directory if it still exists, or removes the record.
func (r *run) record() {
	if !fsx.IsDir(r.u.config.Dir()) {
		return
	}
	r.u.keep(Record{At: r.at, Mode: r.plan.Scope.Mode, Left: r.left, Later: r.account.Later})
}

// ending triggers process shutdown one second after sending the summary.
func (u *Uninstall) ending() {
	u.mu.Lock()
	end := u.end
	u.mu.Unlock()
	if end != nil {
		time.AfterFunc(time.Second, end)
	}
}
