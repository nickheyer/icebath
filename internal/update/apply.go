package update

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// Progress reports an update step or transient status line.
type Progress struct {
	// Line is a completed step or warning message.
	Line string
	// Status is the current transient activity message.
	Status string
}

// Question is an error requiring user confirmation via --yes.
type Question struct {
	Text string
}

func (q *Question) Error() string {
	return q.Text + " Re-run with /update --yes to confirm."
}

// run tracks an active self-update execution.
type run struct {
	u       *Updater
	id      string
	plan    *Plan
	opts    Options
	receipt *Receipt
	tell    func(Progress)
	holder  holder
}

// say emits a progress line to the caller, update log, and event subscribers.
func (r *run) say(line string) {
	if line == "" {
		return
	}
	if r.tell != nil {
		r.tell(Progress{Line: line})
	}
	r.u.note(r.receipt.ID, line)
	r.u.emit(Event{Kind: Stepped, Text: line, Update: r.receipt.ID})
}

// status sends a transient status update to the caller and to every watcher of the update.
func (r *run) status(text string) {
	if r.tell != nil {
		r.tell(Progress{Status: text})
	}
	r.u.emit(Event{Kind: Progressed, Text: text, Update: r.receipt.ID})
}

// edit mutates the active receipt under u.mu.
func (r *run) edit(fn func(*Receipt)) {
	r.u.mu.Lock()
	fn(r.receipt)
	r.u.mu.Unlock()
}

// save mutates the active receipt under u.mu and persists a cloned snapshot outside u.mu.
func (r *run) save(fn func(*Receipt)) {
	r.u.mu.Lock()
	if fn != nil {
		fn(r.receipt)
	}
	snap := r.receipt.clone()
	r.u.mu.Unlock()
	r.u.keep(&snap)
}

// snapshot returns an independent deep copy of the active receipt under u.mu.
func (r *run) snapshot() Receipt {
	r.u.mu.Lock()
	defer r.u.mu.Unlock()
	return r.receipt.clone()
}

// step records a step on the receipt, persists it, and logs the detail.
func (r *run) step(name string, ok bool, detail string) {
	r.save(func(rec *Receipt) {
		rec.step(name, ok, detail)
	})
	r.say(detail)
}

// updateID generates a 12-character random hex ID.
func updateID() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Current returns the active update receipt, or false if none is running.
func (u *Updater) Current() (Receipt, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.current == nil {
		return Receipt{}, false
	}
	return u.current.receipt.clone(), true
}

// Apply updates icebath to the latest build on its channel, emitting progress steps and returning the update receipt. Returns *Question
// when confirmation is required.
func (u *Updater) Apply(ctx context.Context, opts Options, tell func(Progress)) (*Receipt, error) {
	in, b := install.Current(), install.Running()
	r := &run{u: u, id: install.ID(), opts: opts, tell: tell}
	r.receipt = &Receipt{ID: updateID(), Install: r.id, Program: in.Program, PID: os.Getpid(), By: cmp.Or(opts.By, "service"),
		Profile: opts.Profile, Started: time.Now(), Outcome: Going, From: b, Route: route(in)}
	if refused := refusal(in, u.config); refused != nil {
		r.receipt.step("admission", false, refused.Words)
		r.receipt.finish(Refused, refused.Words)
		u.keep(r.receipt)
		return r.receipt, refused
	}
	r.holder = holder{PID: os.Getpid(), Profile: opts.Profile, Update: r.receipt.ID, Doing: "planning an update", Since: time.Now()}
	if here := u.presence(); here != nil {
		r.holder.Purpose = string(here.Self().Purpose)
	}
	release, other, err := lockUpdate(r.id, r.holder)
	if err != nil {
		return nil, err
	}
	if other != nil {
		return nil, errors.New("Another update is already running: " + other.said() + " Follow progress on the Update page.")
	}
	defer release()
	u.mu.Lock()
	u.current = r
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.current = nil
		u.mu.Unlock()
	}()
	u.settle(r.id, in.Program)
	err = r.apply(ctx)
	snap := r.snapshot()
	return &snap, err
}

// apply executes the update under the update lock and finalizes the receipt.
func (r *run) apply(ctx context.Context) (err error) {
	u := r.u
	defer func() {
		// Record the stop reason if steps were already written before confirmation.
		if question, asked := errors.AsType[*Question](err); asked {
			var snap Receipt
			var keep bool
			r.edit(func(rec *Receipt) {
				if len(rec.Steps) > 0 {
					rec.finish(FailedOutcome, question.Text+" No changes were made while waiting for confirmation.")
					snap = rec.clone()
					keep = true
				}
			})
			if keep {
				u.keep(&snap)
			}
			return
		}
		r.save(func(rec *Receipt) {
			switch {
			case rec.Outcome != Going:
			case err == nil:
				rec.finish(Success, "")
			default:
				rec.finish(FailedOutcome, err.Error())
			}
		})
		if err != nil {
			u.emit(Event{Kind: Failed, Text: err.Error(), Update: r.receipt.ID})
		}
	}()
	r.say("Checking the channel for the latest build...")
	p, err := u.Plan(ctx, r.opts)
	if err != nil {
		return err
	}
	r.plan = p
	r.edit(func(rec *Receipt) {
		rec.Channel, rec.Route = p.Channel, p.Route
		rec.Target = cmp.Or(p.Target.Tag, p.Target.Commit)
	})
	if !p.Moves {
		said := cmp.Or(p.Waits, "Already on the latest build of "+p.Channel+": "+p.Build.Shown()+".")
		r.edit(func(rec *Receipt) {
			rec.finish(Current, said)
		})
		r.say(said)
		p.saw()
		return nil
	}
	if p.Back && !r.opts.Yes {
		return &Question{Text: fmt.Sprintf("The %s channel build (%s) is older than the running build (%s).", p.Channel, p.Target.Version,
			p.Build.Shown())}
	}
	for _, line := range p.Said()[2:] {
		r.say(line)
	}
	staged, checkout, err := r.fetch(ctx)
	if err != nil {
		return err
	}
	undo := func() {
		os.Remove(staged)
		if checkout != nil {
			if err := r.undo(context.WithoutCancel(ctx), checkout); err != nil {
				r.say(err.Error())
			}
		}
	}
	built, err := install.Read(staged)
	if err != nil {
		undo()
		return err
	}
	if built.Epoch < p.Build.Epoch {
		undo()
		return r.hold(built)
	}
	h := r.handover(ctx, built)
	if question := h.question(built.Shown()); question != "" && !r.opts.Yes {
		undo()
		return &Question{Text: question}
	}
	r.save(func(rec *Receipt) {
		to := built
		rec.To, rec.Checked = &to, p.Checked
		rec.step("plan", true, "Updating "+p.Build.Shown()+" to "+built.Shown()+" on "+p.Channel+".")
	})
	r.holder.doing(r.id, "updating to "+built.Shown())
	u.emit(Event{Kind: Started, Text: "Updating icebath to " + built.Shown() + ".", Version: built.Shown(), Update: r.receipt.ID})
	r.backup(ctx)
	if err := r.ask(ctx, h, built.Shown()); err != nil {
		r.callOff(h, built)
		undo()
		return err
	}
	since := time.Now()
	aside, err := swap(r.id, r.receipt.ID, staged, p.Install.Program)
	if err != nil {
		r.callOff(h, built)
		undo()
		return err
	}
	swapped := "Installed " + built.Shown() + " in place of " + p.Build.Shown() + " at " + p.Install.Program + "."
	if aside != "" {
		swapped += " The previous binary remains at " + aside + " until active processes exit."
	}
	r.step("swap", true, swapped)
	if checkout != nil {
		if err := r.restore(context.WithoutCancel(ctx), checkout); err != nil {
			r.say(err.Error())
		}
	}
	p.saw()
	r.stamp(built)
	r.launchFiles(context.WithoutCancel(ctx))
	r.owe(built)
	// Restore user ownership of the settings directory after an elevated Windows update.
	r.giveBack()
	u.emit(Event{Kind: Changed, Text: "Updated icebath binary to " + built.Shown() + ".", Version: built.Shown(), Update: r.receipt.ID})
	r.handOver(context.WithoutCancel(ctx), h, built, since)
	r.selfDefinition(context.WithoutCancel(ctx), h)
	r.save(func(rec *Receipt) {
		if h.stopsSelf() {
			rec.ask(stepStart, fmt.Sprintf("This icebath server (process %d) was started by hand and stops once its active work finishes, so "+
				"it does not keep running %s. Start it again with icebath server to run %s.", h.self.PID, p.Build.Shown(), built.Shown()))
		}
		rec.finish(Success, "")
	})
	r.close(h, built)
	return nil
}

// fetch downloads and verifies the release or builds from the source checkout.
func (r *run) fetch(ctx context.Context) (string, *checkoutState, error) {
	if r.plan.Route == routeCheckout {
		return r.buildCheckout(ctx)
	}
	staged, err := r.fetchRelease(ctx)
	return staged, nil, err
}

// hold cancels or records a held update when the target uses an older data format.
func (r *run) hold(built install.Build) error {
	p := r.plan
	why := fmt.Sprintf("%s supports data format %d, but this build uses format %d.",
		built.Shown(), built.Epoch, p.Build.Epoch)
	if built.Epoch == 0 {
		why = built.Shown() + " does not declare a data format and may be incompatible with this build's data."
	}
	if p.Following.From == fromAsked {
		return errors.New(why + " No changes were made. To downgrade anyway, restore a backup from " + built.Shown() +
			" in /backup and update again.")
	}
	said := why + " Staying on " + p.Build.Shown() + " until a newer " + p.Channel + " build supports it."
	r.edit(func(rec *Receipt) {
		rec.step("compatibility", true, said)
		rec.finish(Held, said)
	})
	r.say(said)
	return nil
}

// backup creates a pre-update backup according to options and backup config.
func (r *run) backup(ctx context.Context) {
	if r.u.backups == nil {
		return
	}
	taken := r.u.backups.BeforeUpdate(ctx, r.opts.Backup, r.say)
	detail := "Skipped pre-update backup."
	switch {
	case taken.Archive != "":
		detail = "Created pre-update backup: snapshot " + taken.Snapshot + " and archive " + taken.Archive + "."
	case taken.Snapshot != "":
		detail = "Created pre-update snapshot: " + taken.Snapshot + "."
	}
	r.save(func(rec *Receipt) {
		rec.Backup = &Backed{Snapshot: taken.Snapshot, Archive: taken.Archive, Problems: append([]string(nil), taken.Problems...)}
		rec.step("backup", len(taken.Problems) == 0, detail)
	})
	r.say(detail)
	for _, problem := range taken.Problems {
		r.say(problem)
	}
}

// callOff notifies other processes that the update was canceled.
func (r *run) callOff(h *handover, built install.Build) {
	if h.asked == nil {
		return
	}
	h.asked.Off("The update to " + built.Shown() + " was canceled, so no changes were made.")
	h.asked.WaitNoticed(context.Background(), noticeGrace)
	h.asked.Close()
}

// stamp updates the install stamp file with the new version and commit.
func (r *run) stamp(built install.Build) {
	in := r.plan.Install
	if in.Tree == "" {
		return
	}
	stamp, ok := install.ReadStamp(in.Tree)
	if !ok {
		return
	}
	stamp.Version, stamp.Commit = built.Version, built.Commit
	if err := install.WriteStamp(in.Tree, stamp); err != nil {
		r.edit(func(rec *Receipt) {
			rec.owe("stamp", "Failed to update install stamp in "+in.Tree+": "+err.Error(), "")
		})
		return
	}
	r.edit(func(rec *Receipt) {
		rec.step("stamp", true, "Updated install stamp in "+in.Tree+" to "+built.Shown()+".")
	})
}

// launchFiles rewrites the service definition icebath wrote for this settings folder when the installed program needs another one,
// whether or not its server runs, before any server restarts: a service that is installed but stopped would otherwise start the new
// program with the previous release's definition at the next sign-in or boot. A definition icebath did not write is left alone.
func (r *run) launchFiles(ctx context.Context) {
	line, err := r.u.refreshFolder(ctx, r.plan.Install.Program)
	switch {
	case err != nil:
		r.edit(func(rec *Receipt) {
			rec.owe("launch_files", err.Error(), "The next update or /update restart rewrites it.")
		})
		r.say(err.Error())
	case line != "":
		r.step("launch_files", true, line)
	}
}

// selfDefinition refreshes the service definition of this server before its own restart, and records on h why the restart is skipped
// when the definition launches another program than the one this update installed.
func (r *run) selfDefinition(ctx context.Context, h *handover) {
	if !h.restartSelf {
		return
	}
	if line, err := r.u.refresh(ctx, h.self.Supervisor, r.plan.Install.Program); err != nil {
		r.edit(func(rec *Receipt) {
			rec.owe("launch_files", err.Error(), "The next update or /update restart rewrites it.")
		})
		r.say(err.Error())
	} else if line != "" {
		r.step("launch_files", true, line)
	}
	if h.drift = r.u.drifted(ctx, h.self.Supervisor, r.plan.Install); h.drift != "" {
		r.edit(func(rec *Receipt) {
			rec.ask(StepRestart, h.drift)
		})
	}
}

// close restarts this server if supervised, stops it on incompatible format changes, or notifies the user to restart.
func (r *run) close(h *handover, built install.Build) {
	u := r.u
	switch {
	case h.drift != "":
		r.say(h.drift)
	case h.restartSelf:
		r.say("Restarting server with " + built.Shown() + " via " + h.self.Supervisor.Said() + "...")
		ask, _ := u.Asked(r.opts.Profile, r.opts.Session)
		u.restartSelf(h.self.Supervisor, r.receipt.ID, h.force, ask, built)
	case h.endSelf:
		words := "icebath updated to " + built.Shown() + ", which uses an incompatible data format, so this " +
			purposeSaid(h.self.Purpose) + " exited. Restart icebath or icebath server to run the new version."
		r.say("This " + purposeSaid(h.self.Purpose) + " will exit shortly because " + built.Shown() + " uses an incompatible data format.")
		u.endAfter(5*time.Second, words)
	case h.stopsSelf() && h.force:
		words := "icebath updated to " + built.Shown() + ". This server was started by hand, so it stopped instead of running the old " +
			"version. Start it again with icebath server to run " + built.Shown() + "."
		r.say("Updated icebath to " + built.Shown() + ". This server stops shortly because the update was forced. Start it again with " +
			"icebath server to run the new version.")
		u.endAfter(5*time.Second, words)
	case h.stopsSelf():
		// No service manager would start this server again on the new binary, so it stops at its first idle moment instead of serving
		// the old version, as the other servers started by hand do.
		words := "icebath updated to " + built.Shown() + ". This server was started by hand, so it stopped once its work finished instead of " +
			"running the old version. Start it again with icebath server to run " + built.Shown() + "."
		r.say("Updated icebath to " + built.Shown() + ". This server stops once its active work finishes. Start it again with icebath " +
			"server to run the new version.")
		if here := u.presence(); here != nil {
			here.EndIdle(words)
		}
	case h.self.Purpose == install.Server:
		r.say("Updated icebath to " + built.Shown() + ". Restart this server to run the new version.")
	default:
		r.say("Updated icebath to " + built.Shown() + ". Restart icebath to run the new version.")
	}
	u.emit(Event{Kind: Done, Text: "Updated icebath to " + built.Shown() + ".", Version: built.Shown(), Update: r.receipt.ID})
}

// endAfter ends this process after delay unless the updater closes first.
func (u *Updater) endAfter(delay time.Duration, words string) {
	u.group.Add(1)
	go func() {
		defer u.group.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-u.ctx.Done():
			return
		case <-timer.C:
		}
		if here := u.presence(); here != nil {
			here.End(words)
		}
	}()
}
