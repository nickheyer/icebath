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

// A step of an update as the one who asked hears it
type Progress struct {
	// A line said: a step done, a warning
	Line string
	// What goes on now, said in place of the status before it
	Status string
}

// What the user must agree to before the update goes ahead, which /update --yes, or the same answer on the screen, gives
type Question struct {
	Text string
}

func (q *Question) Error() string {
	return q.Text + " Update again saying yes to go ahead: /update --yes."
}

// The update this process runs
type run struct {
	u       *Updater
	id      string
	plan    *Plan
	opts    Options
	receipt *Receipt
	tell    func(Progress)
	holder  holder
}

// Says a line of the update: to who asked, into the update log, and to the windows that follow updates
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

// Says what goes on now, to who asked alone
func (r *run) status(text string) {
	if r.tell != nil {
		r.tell(Progress{Status: text})
	}
}

// Records a step on the receipt, written at once, and says it
func (r *run) step(name string, ok bool, detail string) {
	r.receipt.step(name, ok, detail)
	r.u.keep(r.receipt)
	r.say(detail)
}

// updateID mints the id for a new update: twelve random hex digits
func updateID() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// The update going on in this process, false when none
func (u *Updater) Current() (Receipt, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.current == nil {
		return Receipt{}, false
	}
	return *u.current.receipt, true
}

// Updates icebath to the newest build of its channel, each step told as it happens: the plan, the new program fetched and checked, the
// hold of one that can't read what this build wrote, the backup, the other processes of the install handed over, the swap, the servers
// started again, the receipt. A Question when the update would move back or close processes and the options don't say yes. An error a
// person reads when it can't go ahead, with nothing changed but what it says. The receipt of the update, nil when none was begun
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
		return nil, errors.New("An update for this icebath is already running: " + other.said() + " Follow it on the Update page.")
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
	u.settle(r.id, in)
	return r.receipt, r.apply(ctx)
}

// The update once it holds the lock, its receipt finished whatever comes of it
func (r *run) apply(ctx context.Context) (err error) {
	u := r.u
	defer func() {
		// Nothing is kept of an update the user has yet to agree to, but what it began to write down
		if question, asked := errors.AsType[*Question](err); asked {
			if len(r.receipt.Steps) > 0 {
				r.receipt.finish(FailedOutcome, question.Text+" Nothing changed, as the update waits for a yes.")
				u.keep(r.receipt)
			}
			return
		}
		switch {
		case r.receipt.Outcome != Going:
		case err == nil:
			r.receipt.finish(Success, "")
		default:
			r.receipt.finish(FailedOutcome, err.Error())
		}
		u.keep(r.receipt)
		if err != nil {
			u.emit(Event{Kind: Failed, Text: err.Error(), Update: r.receipt.ID})
		}
	}()
	r.say("Looking for the newest build of the channel...")
	p, err := u.Plan(ctx, r.opts)
	if err != nil {
		return err
	}
	r.plan = p
	r.receipt.Channel, r.receipt.Route = p.Channel, p.Route
	r.receipt.Target = cmp.Or(p.Target.Tag, p.Target.Commit)
	if !p.Moves {
		said := cmp.Or(p.Waits, "This icebath is the newest build of "+p.Channel+": "+p.Build.Shown()+".")
		r.receipt.finish(Current, said)
		r.say(said)
		p.saw()
		return nil
	}
	if p.Back && !r.opts.Yes {
		return &Question{Text: fmt.Sprintf("The %s channel's build, %s, is older than this build, %s.", p.Channel, p.Target.Version,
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
	h := r.handover(built)
	if question := h.question(built.Shown()); question != "" && !r.opts.Yes {
		undo()
		return &Question{Text: question}
	}
	r.receipt.To, r.receipt.Checked = &built, p.Checked
	r.receipt.step("plan", true, "Updating "+p.Build.Shown()+" to "+built.Shown()+" of "+p.Channel+".")
	u.keep(r.receipt)
	r.holder.doing(r.id, "updating to "+built.Shown())
	u.emit(Event{Kind: Started, Text: "icebath is updating to " + built.Shown() + ".", Version: built.Shown(), Update: r.receipt.ID})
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
	swapped := "Put " + built.Shown() + " in place of " + p.Build.Shown() + " at " + p.Install.Program + "."
	if aside != "" {
		swapped += " The old program waits beside it as " + aside + " until nothing runs it."
	}
	r.step("swap", true, swapped)
	if checkout != nil {
		if err := r.restore(context.WithoutCancel(ctx), checkout); err != nil {
			r.say(err.Error())
		}
	}
	p.saw()
	r.stamp(built)
	r.owe(built)
	// An update run as administrator on Windows gives the user back what it made in the settings folder, as alpha did after one
	r.giveBack()
	u.emit(Event{Kind: Changed, Text: "icebath " + built.Shown() + " is in place.", Version: built.Shown(), Update: r.receipt.ID})
	r.handOver(context.WithoutCancel(ctx), h, built, since)
	r.receipt.finish(Success, "")
	u.keep(r.receipt)
	r.close(h, built)
	return nil
}

// Fetches the new program into the staged file: the release downloaded and checked, or the checkout moved and built
func (r *run) fetch(ctx context.Context) (string, *checkoutState, error) {
	if r.plan.Route == routeCheckout {
		return r.buildCheckout(ctx)
	}
	staged, err := r.fetchRelease(ctx)
	return staged, nil, err
}

// Stays on this build, as the new program keeps things older than this build wrote: held for a channel the install follows, refused for
// one named for this update alone
func (r *run) hold(built install.Build) error {
	p := r.plan
	why := fmt.Sprintf("%s reads icebath's data up to state format %d, and this build wrote state format %d, which it can't read.",
		built.Shown(), built.Epoch, p.Build.Epoch)
	if built.Epoch == 0 {
		why = built.Shown() + " does not declare a state format, so it may not be able to read this build's data."
	}
	if p.Following.From == fromAsked {
		return errors.New(why + " Nothing changed. To move back anyway, restore a backup taken with " + built.Shown() +
			" in /backup, then update again.")
	}
	said := why + " icebath stays on " + p.Build.Shown() + " until a newer " + p.Channel + " build can read it."
	r.receipt.step("compatibility", true, said)
	r.receipt.finish(Held, said)
	r.say(said)
	return nil
}

// Takes the backup before the update, as the options or the settings of backups say. What it took on the receipt
func (r *run) backup(ctx context.Context) {
	if r.u.backups == nil {
		return
	}
	taken := r.u.backups.BeforeUpdate(ctx, r.opts.Backup, r.say)
	r.receipt.Backup = &Backed{Snapshot: taken.Snapshot, Archive: taken.Archive, Problems: taken.Problems}
	detail := "Took no backup before the update."
	switch {
	case taken.Archive != "":
		detail = "Took a backup before the update: snapshot " + taken.Snapshot + " and archive " + taken.Archive + "."
	case taken.Snapshot != "":
		detail = "Took a snapshot before the update: " + taken.Snapshot + "."
	}
	r.receipt.step("backup", len(taken.Problems) == 0, detail)
	r.u.keep(r.receipt)
	r.say(detail)
	for _, problem := range taken.Problems {
		r.say(problem)
	}
}

// Calls the ask of the other processes off, the update not going ahead
func (r *run) callOff(h *handover, built install.Build) {
	if h.asked == nil {
		return
	}
	h.asked.Off("The update to " + built.Shown() + " did not go ahead, so nothing changed.")
	h.asked.Close()
}

// Keeps the version and commit of the new program in the stamp of the folder an installer made, when there is one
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
		r.receipt.owe("stamp", "The install stamp in "+in.Tree+" could not be written: "+err.Error(), "")
		return
	}
	r.receipt.step("stamp", true, "The install stamp in "+in.Tree+" now records "+built.Shown()+".")
}

// What this process does once the update is over: started again by its service manager, ended once the one who asked heard the end, or
// told to start again
func (r *run) close(h *handover, built install.Build) {
	u := r.u
	switch {
	case h.restartSelf:
		r.say("This server starts again on " + built.Shown() + " through " + h.self.Supervisor.Said() + " in a moment.")
		u.group.Add(1)
		go func() {
			defer u.group.Done()
			time.Sleep(3 * time.Second)
			if err := restart(context.Background(), h.self.Supervisor, true, r.sudo); err != nil {
				u.note(r.receipt.ID, "This server could not start itself again: "+err.Error())
			}
		}()
	case h.endSelf:
		words := "icebath was updated to " + built.Shown() + ", which keeps things in a way this version can't read, so this " +
			purposeSaid(h.self.Purpose) + " closed. Open icebath again, or start icebath server again, to run it."
		r.say("This " + purposeSaid(h.self.Purpose) + " closes in a moment, as " + built.Shown() + " keeps things in a way it can't read.")
		u.group.Add(1)
		go func() {
			defer u.group.Done()
			time.Sleep(5 * time.Second)
			if here := u.presence(); here != nil {
				here.End(words)
			}
		}()
	case h.self.Purpose == install.Server:
		r.say("icebath is updated to " + built.Shown() + ". This server runs the old version until it is stopped and started again.")
	default:
		r.say("icebath is updated to " + built.Shown() + ". Close icebath and open it again to run it.")
	}
	u.emit(Event{Kind: Done, Text: "icebath is updated to " + built.Shown() + ".", Version: built.Shown(), Update: r.receipt.ID})
}
