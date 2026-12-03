package update

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The other icebath processes of the install and what the update does with each: a server its service manager runs is started again
// through it once the new program is in place; every other terminal and server ends once its work is done when the new program keeps things
// in a way the old one can't read, and is told to start again when it does not
type handover struct {
	// The processes, and what the update wants of each
	processes []install.Process
	wants     map[int]install.Want
	// The new program keeps things in a way the old one can't read
	epoch bool
	// This process: started again by its service manager, or ended once the update is over
	restartSelf, endSelf bool
	self                 install.Process
	asked                *install.Asked
}

// What the update does with each process of the install, the new program's build decided
func (r *run) handover(built install.Build) *handover {
	h := &handover{wants: map[int]install.Want{}, epoch: built.Epoch != r.plan.Build.Epoch}
	restarts := r.u.config.GetBool(updatesconfig.Restart) && !r.opts.NoRestart
	if here := r.u.presence(); here != nil {
		h.self = here.Self()
	} else {
		h.self = install.Process{PID: os.Getpid(), Purpose: install.Window, Supervisor: install.Supervised()}
	}
	h.restartSelf = restarts && h.self.Purpose == install.Server && h.self.Supervisor.Kind != ""
	h.endSelf = h.epoch && !h.restartSelf
	for _, p := range install.OfInstall(install.Processes(), r.id) {
		if p.PID == h.self.PID {
			continue
		}
		h.processes = append(h.processes, p)
		switch {
		case restarts && p.Purpose == install.Server && p.Supervisor.Kind != "":
			h.wants[p.PID] = install.Spare
		case h.epoch:
			h.wants[p.PID] = install.End
		default:
			h.wants[p.PID] = install.Notice
		}
	}
	return h
}

// The processes the update ends, this one among them when it does
func (h *handover) ending() []install.Process {
	var out []install.Process
	for _, p := range h.processes {
		if h.wants[p.PID] == install.End {
			out = append(out, p)
		}
	}
	return out
}

// What the person agrees to before an update that ends processes goes ahead; empty when it ends none
func (h *handover) question(version string) string {
	ending := h.ending()
	if len(ending) == 0 && !h.endSelf {
		return ""
	}
	var named []string
	for _, p := range ending {
		named = append(named, processSaid(p))
	}
	if h.endSelf {
		named = append(named, "this "+purposeSaid(h.self.Purpose))
	}
	return fmt.Sprintf("icebath %s keeps things in a way this version can't read, so the update closes %s once the work going on in them "+
		"ends, and they run %s when they are opened or started again.", version, strs.And(named), version)
}

// A process as a person names it
func processSaid(p install.Process) string {
	said := purposeSaid(p.Purpose) + " " + fmt.Sprint(p.PID)
	if p.Profile != "" {
		said += " on " + p.Profile
	}
	return said
}

func purposeSaid(purpose install.Purpose) string {
	if purpose == install.Server {
		return "icebath server"
	}
	return "window"
}

// Asks the processes to wait and, those the update ends, to finish their work, waiting for them at most the drain deadline
func (r *run) ask(ctx context.Context, h *handover, version string) error {
	if len(h.processes) == 0 {
		return nil
	}
	here := r.u.presence()
	if here == nil {
		return nil
	}
	until := time.Now().Add(r.u.config.GetDuration(updatesconfig.Drain))
	coming := "icebath is updating to " + version + ", from " + purposeSaid(h.self.Purpose) + " " + fmt.Sprint(h.self.PID) + "."
	if len(h.ending()) > 0 {
		coming += " This icebath closes once its work is done, as " + version + " keeps things in a way it can't read."
	}
	asked, err := here.Asking(install.Ask{Reason: install.Updating, Install: r.id, Want: install.Notice, Wants: h.wants, Until: until,
		Coming: coming})
	if err != nil {
		return err
	}
	h.asked = asked
	for _, p := range h.processes {
		r.receipt.Processes = append(r.receipt.Processes, Handed{PID: p.PID, Purpose: string(p.Purpose), Profile: p.Profile,
			Supervisor: p.Supervisor.Said(), Want: string(h.wants[p.PID])})
	}
	if ending := h.ending(); len(ending) > 0 {
		r.say(fmt.Sprintf("Waiting for %s to finish the work going on in them, at most %s…", strs.Count(len(ending), "other icebath"),
			strs.Span(time.Until(until).Round(time.Second))))
		for _, ack := range asked.Wait(ctx) {
			r.answered(ack)
			if ack.State == install.Busy {
				r.say(fmt.Sprintf("Process %d is still busy (%s), and closes with that work cut short.", ack.PID, ack.Doing))
			}
		}
	}
	return ctx.Err()
}

// Records how a process answered
func (r *run) answered(ack install.Ack) {
	for i := range r.receipt.Processes {
		if r.receipt.Processes[i].PID == ack.PID {
			r.receipt.Processes[i].Answer = ack.State
		}
	}
}

// Settles the ask once the new program is in place: the processes the update ends end, the others are told; the servers their service
// managers run started again on the new program and awaited; what is owed by the person recorded
func (r *run) handOver(ctx context.Context, h *handover, built install.Build, since time.Time) {
	if h.asked == nil {
		return
	}
	words := "icebath was updated to " + built.Shown() + " from " + purposeSaid(h.self.Purpose) + " " + fmt.Sprint(h.self.PID) + "."
	if h.epoch {
		words += " It keeps things in a way the old version can't read, so this icebath closed. Open icebath again, or start icebath " +
			"server again, to run " + built.Shown() + "."
	} else {
		words += " Close this window and open icebath again, or stop icebath server and start it again, to run it."
	}
	if err := h.asked.Go(words); err != nil {
		r.say("The other processes could not be told the update is done: " + err.Error())
	}
	defer h.asked.Close()
	// Those that end are given a moment to close before what started them again looks
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && len(gone(h.asked.Gone(), h.ending())) < len(h.ending()) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	ended := h.asked.Gone()
	for i, handed := range r.receipt.Processes {
		p := install.Process{PID: handed.PID}
		for _, known := range h.processes {
			if known.PID == handed.PID {
				p = known
			}
		}
		switch h.wants[p.PID] {
		case install.End:
			if slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID }) {
				r.receipt.Processes[i].Outcome = "closed"
			} else {
				r.receipt.Processes[i].Outcome = "still running the old version"
				r.receipt.ask(StepRestart, fmt.Sprintf("%s did not close and runs the old version until it is stopped and started again.",
					processSaid(p)))
			}
		case install.Notice:
			r.receipt.Processes[i].Outcome = "told"
			if p.Purpose == install.Server {
				r.receipt.ask(StepRestart, fmt.Sprintf("icebath server %d runs the old version until it is stopped and started again.", p.PID))
			}
		case install.Spare:
			r.restartServer(ctx, p, built, since, i)
		}
	}
}

// Those of the processes that are gone
func gone(ended, of []install.Process) []install.Process {
	var out []install.Process
	for _, p := range of {
		if slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID }) {
			out = append(out, p)
		}
	}
	return out
}

// A program run with sudo as it can run here, by what the updater was handed; through sudo -n where it was handed none
func (r *run) sudo(ctx context.Context, argv []string) ([]string, string, error) {
	if r.u.sudo == nil {
		return append([]string{"sudo", "-n"}, argv[1:]...), "", nil
	}
	return r.u.sudo(ctx, r.u.config, argv)
}

// Starts a server again through its service manager and waits for it to run the new program
func (r *run) restartServer(ctx context.Context, p install.Process, built install.Build, since time.Time, i int) {
	r.say("Starting icebath server " + fmt.Sprint(p.PID) + " again through " + p.Supervisor.Said() + "…")
	if err := restart(ctx, p.Supervisor, false, r.sudo); err != nil {
		r.receipt.Processes[i].Outcome = "not started again"
		r.receipt.ask(StepRestart, fmt.Sprintf("icebath server %d was not started again (%v). Start it with %s.", p.PID, err,
			restartCommand(p.Supervisor)))
		r.say(err.Error())
		return
	}
	if cameBack(ctx, r.id, p.Supervisor, built, since) {
		r.receipt.Processes[i].Outcome = "started again on " + built.Shown()
		r.step(StepRestart, true, "icebath server runs "+built.Shown()+" under "+p.Supervisor.Said()+".")
		return
	}
	r.receipt.Processes[i].Outcome = "not seen again"
	r.receipt.owe(StepRestart, fmt.Sprintf("icebath server under %s was asked to start again and was not seen running %s.",
		p.Supervisor.Said(), built.Shown()), "Doctor looks again, and "+restartCommand(p.Supervisor)+" starts it.")
}
