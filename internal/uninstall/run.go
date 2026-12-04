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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What became of one leftover in an uninstall
type Outcome string

const (
	Stopped Outcome = "stopped"
	Removed Outcome = "removed"
	// Removed once icebath ended, by the program that finishes the uninstall
	Later  Outcome = "later"
	Kept   Outcome = "kept"
	Failed Outcome = "failed"
)

// What became of one leftover, as the account tells it
type Done struct {
	Title, Where, Profile string
	Outcome               Outcome
	// Why it stays, what failed, or what is done once icebath ended, in a sentence
	Why string
}

// What an uninstall tells as it goes: what it does now, or what became of a leftover
type Step struct {
	Doing string
	Done  *Done
}

// What an uninstall did, every leftover of its plan with what became of it
type Account struct {
	Scope Scope
	Done  []Done
	// File the program that finishes once icebath ended writes what it did to, empty when nothing waits for that
	Later string
	// This process ends now that the account is told, as the program or every profile's data went and no window of it asked
	Ends bool
	// Words for the person the registrants have once it ended, such as how to install icebath again
	Notes []string
}

// Words of why a held file goes later
const heldWhy = "Windows keeps the files of a running program, so it goes once icebath closes."

// Stops and removes what the scope takes once the person typed the word that confirms it, the name of the computer, telling each step as it
// goes. One uninstall runs at a time, and one that started runs to its end whoever stops listening
func (u *Uninstall) Run(ctx context.Context, scope Scope, confirm string, told func(Step)) (Account, error) {
	u.mu.Lock()
	if u.running {
		u.mu.Unlock()
		return Account{}, Refused("An uninstall runs here already. Wait for it to end.")
	}
	u.running = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.running = false
		u.mu.Unlock()
	}()
	plan, err := u.Plan(ctx, scope)
	if err != nil {
		return Account{}, err
	}
	if !confirmed(confirm, plan.Confirm) {
		if plan.Computer == "" {
			return Account{}, Refused("Type uninstall to confirm the uninstall.")
		}
		return Account{}, Refused(fmt.Sprintf("Type %s, the name of the computer icebath goes from, to confirm the uninstall.", plan.Confirm))
	}
	if err := plan.empty(); err != nil {
		return Account{}, err
	}
	r := &run{u: u, plan: plan, told: told, asker: AskerOf(ctx), at: time.Now()}
	return r.do(context.WithoutCancel(ctx)), nil
}

// One uninstall under way
type run struct {
	u     *Uninstall
	plan  Plan
	told  func(Step)
	asker Asker
	at    time.Time

	account Account
	// What was not removed and should have been, for the record
	left []Left
	// Files and folders removed once icebath ended, folders removed then while empty, and what of the account waits on them
	later, prune []string
	pending      []Done
}

func (r *run) doing(text string) {
	if r.told != nil {
		r.told(Step{Doing: text})
	}
}

// Adds what became of the leftover to the account and tells it
func (r *run) done(done Done) {
	r.account.Done = append(r.account.Done, done)
	if r.told != nil {
		r.told(Step{Done: &done})
	}
}

// What became of the item, its paths kept in the record when it did not go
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

// Error as a sentence a person reads
func sentence(err error) string {
	return strs.Sentence(err.Error())
}

func (r *run) do(ctx context.Context) Account {
	scope := r.plan.Scope
	r.account.Scope = scope
	// Until it ends, the record says the uninstall started, so one cut short is told by the doctor
	r.recordStart()
	var running, rest []Item
	for _, it := range r.plan.Items {
		switch {
		case !it.Goes || it.folder != "":
		case it.Runs:
			running = append(running, it)
		default:
			rest = append(rest, it)
		}
	}
	if len(running) > 0 {
		r.doing("Stopping " + strs.Count(len(running), "thing") + " that run")
		for _, it := range running {
			r.remove(ctx, it, Stopped)
		}
	}
	r.stopHere()
	if len(rest) > 0 {
		r.doing("Removing " + strs.Count(len(rest), "thing"))
		for _, it := range rest {
			r.remove(ctx, it, Removed)
		}
	}
	if scope.data() {
		r.wipe()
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

// Profiles whose running things this process stops with their data kept: every profile whose data stays when the program goes. Those whose
// data goes are stopped by their delete, which removes what their sandboxes keep too
func (r *run) touched() []string {
	scope := r.plan.Scope
	if !scope.program() {
		return nil
	}
	var out []string
	for _, name := range r.plan.Profiles {
		if !scope.takes(name) {
			out = append(out, name)
		}
	}
	return out
}

// Stops what this process runs for each profile the uninstall leaves the data of as the program goes: its runs, chat connections,
// sandboxes, background processes and whatever else each feature runs for it, what a sandbox keeps kept
func (r *run) stopHere() {
	names := r.touched()
	if len(names) == 0 {
		return
	}
	r.doing("Stopping what icebath runs here for " + strs.Count(len(names), "profile"))
	for _, name := range names {
		it := Item{Leftover: Leftover{Title: "What icebath runs for the profile " + name, Where: "Installed version", Profile: name}}
		if err := r.u.profiles.Registry.Stop(name); err != nil {
			r.settle(it, Failed, sentence(err))
			continue
		}
		r.settle(it, Stopped, "")
	}
}

// Stops or removes the item: its Remove, then each of its paths, a held one left for once icebath ended
func (r *run) remove(ctx context.Context, it Item, outcome Outcome) {
	if it.Remove != nil {
		if err := it.Remove(ctx); err != nil {
			r.settle(it, Failed, sentence(err))
			return
		}
	}
	why := ""
	var failed []string
	for _, path := range it.Paths {
		switch err := removePath(path); {
		case err == nil:
			r.prune = append(r.prune, prune(path)...)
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

// Removes the data of the profiles the scope takes: every feature removes what it keeps of each profile elsewhere, then the folder goes.
// All of them go with the folder of the settings; a named one goes as a delete of it does, the windows on it moved to the default
// profile, and the default profile is emptied and made again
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
		r.doing("Removing the data of every profile")
		broken := map[string]string{}
		for _, name := range r.plan.Profiles {
			if err := r.u.profiles.Registry.Delete(name); err != nil {
				broken[name] = "What icebath keeps of the profile elsewhere could not all be removed: " + sentence(err)
			}
		}
		err := removePath(r.u.config.Dir())
		for _, name := range r.plan.Profiles {
			r.u.config.Forget(name)
			it := folders[name]
			switch {
			case err != nil && !held(err):
				r.settle(it, Failed, sentence(err))
			case broken[name] != "":
				r.settle(it, Failed, broken[name])
			case err != nil:
				r.settle(it, Later, heldWhy)
			default:
				r.settle(it, Removed, "")
			}
		}
		switch {
		case err == nil:
			r.settle(settings, Removed, "")
		case held(err):
			r.settle(settings, Later, heldWhy)
		default:
			r.settle(settings, Failed, sentence(err))
		}
		// A process that closes after this one may write to the folder again, so it goes once more when every icebath ended
		r.later = append(r.later, r.u.config.Dir())
		return
	}
	for _, name := range scope.Profiles {
		r.doing("Removing the data of " + name)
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
			r.settle(it, Removed, strings.Join(done.Done, " "))
		}
	}
}

// Empties the default profile, which every icebath needs: every feature removes what it keeps of it, its folder goes and is made again
// empty, and its settings are read again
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
		r.settle(it, Removed, "The default profile starts again empty.")
	}
}

// Hands what could not go while icebath runs to the program that finishes once it ended, then tells what waits on it
func (r *run) finishing() {
	r.later = slices.DeleteFunc(strs.Unique(r.later), func(path string) bool { return guarded(path) != nil })
	if len(r.later) == 0 {
		return
	}
	wait := 0
	if r.asker.Pid > 0 && r.asker.Pid != os.Getpid() {
		wait = r.asker.Pid
	}
	log := finishLog(r.at)
	err := r.u.finish(finish{paths: strs.Unique(r.later), prune: strs.Unique(r.prune), wait: wait, log: log})
	for _, done := range r.pending {
		if err != nil {
			done.Outcome, done.Why = Failed, strs.Sentence(err.Error())
		}
		r.done(done)
	}
	if err == nil {
		r.account.Later = log
	}
}

// Writes the record of an uninstall under way, where the folder of the settings stays: everything it is to remove, said to be left until
// the uninstall ends and the record is written again
func (r *run) recordStart() {
	if r.plan.Scope.everyone() {
		return
	}
	record := Record{At: r.at, Mode: r.plan.Scope.Mode}
	for _, it := range r.plan.Items {
		if it.Goes && it.folder == "" {
			record.Left = append(record.Left, Left{Title: it.Title, Where: it.Where, Profile: it.Profile, Paths: it.Paths,
				Why: "The uninstall stopped before it got to this."})
		}
	}
	r.u.keep(record)
}

// Writes what the uninstall left behind where the folder of the settings stays, removing the record when it left nothing
func (r *run) record() {
	if r.plan.Scope.everyone() {
		return
	}
	r.u.keep(Record{At: r.at, Mode: r.plan.Scope.Mode, Left: r.left, Later: r.account.Later})
}

// Ends this process a moment after the account was told, so the window that asked reads it whole
func (u *Uninstall) ending() {
	u.mu.Lock()
	end := u.end
	u.mu.Unlock()
	if end != nil {
		time.AfterFunc(time.Second, end)
	}
}
