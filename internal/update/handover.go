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

// handover coordinates restarting supervised servers and stopping incompatible processes during an update.
type handover struct {
	// Other installation processes and their requested handover actions.
	processes []install.Process
	wants     map[int]install.Want
	// epoch is true when the new binary uses an incompatible data format.
	epoch bool
	// State for the current process: restart via supervisor or exit after update.
	restartSelf, endSelf bool
	self                 install.Process
	asked                *install.Asked
}

// handover determines the handover plan for all processes in the installation.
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

// ending returns processes that the update will ask to exit.
func (h *handover) ending() []install.Process {
	var out []install.Process
	for _, p := range h.processes {
		if h.wants[p.PID] == install.End {
			out = append(out, p)
		}
	}
	return out
}

// question returns a confirmation prompt when the update will close processes.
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
	return fmt.Sprintf("icebath %s uses an incompatible data format, so %s will close after active work finishes and run %s on next "+
		"startup.", version, strs.And(named), version)
}

// processSaid formats a process label for user-facing messages.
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

// ask notifies other processes of the pending update and waits for incompatible processes to drain.
func (r *run) ask(ctx context.Context, h *handover, version string) error {
	if len(h.processes) == 0 {
		return nil
	}
	here := r.u.presence()
	if here == nil {
		return nil
	}
	until := time.Now().Add(r.u.config.GetDuration(updatesconfig.Drain))
	coming := "Updating icebath to " + version + " from " + purposeSaid(h.self.Purpose) + " " + fmt.Sprint(h.self.PID) + "."
	if len(h.ending()) > 0 {
		coming += " This process will exit after its current work finishes because " + version + " uses an incompatible data format."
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
		r.say(fmt.Sprintf("Waiting up to %[2]s for %[1]s to finish active work...", strs.Count(len(ending), "other icebath"),
			strs.Span(time.Until(until).Round(time.Second))))
		for _, ack := range asked.Wait(ctx) {
			r.answered(ack)
			if ack.State == install.Busy {
				r.say(fmt.Sprintf("Process %d is still busy (%s) and will exit immediately.", ack.PID, ack.Doing))
			}
		}
	}
	return ctx.Err()
}

// answered records an acknowledgment from another process.
func (r *run) answered(ack install.Ack) {
	for i := range r.receipt.Processes {
		if r.receipt.Processes[i].PID == ack.PID {
			r.receipt.Processes[i].Answer = ack.State
		}
	}
}

// handOver notifies processes that the new binary is in place, waits for exiting processes, and restarts supervised servers.
func (r *run) handOver(ctx context.Context, h *handover, built install.Build, since time.Time) {
	if h.asked == nil {
		return
	}
	words := "icebath updated to " + built.Shown() + " from " + purposeSaid(h.self.Purpose) + " " + fmt.Sprint(h.self.PID) + "."
	if h.epoch {
		words += " Data format changed, so this process exited. Restart icebath or icebath server to run " + built.Shown() + "."
	} else {
		words += " Restart this window or icebath server to run the new version."
	}
	if err := h.asked.Go(words); err != nil {
		r.say("Failed to notify other processes of update completion: " + err.Error())
	}
	defer h.asked.Close()
	// Allow exiting processes a brief grace period before checking status.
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
				r.receipt.Processes[i].Outcome = "still running old version"
				r.receipt.ask(StepRestart, fmt.Sprintf("%s did not exit and is still running the old version until restarted.",
					processSaid(p)))
			}
		case install.Notice:
			r.receipt.Processes[i].Outcome = "notified"
			if p.Purpose == install.Server {
				r.receipt.ask(StepRestart, fmt.Sprintf("icebath server %d is running the old version until restarted.", p.PID))
			}
		case install.Spare:
			r.restartServer(ctx, p, built, since, i)
		}
	}
}

// gone returns the subset of processes present in ended.
func gone(ended, of []install.Process) []install.Process {
	var out []install.Process
	for _, p := range of {
		if slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID }) {
			out = append(out, p)
		}
	}
	return out
}

// sudo wraps argv using the configured sudo helper, or defaults to sudo -n.
func (r *run) sudo(ctx context.Context, argv []string) ([]string, string, error) {
	if r.u.sudo == nil {
		return append([]string{"sudo", "-n"}, argv[1:]...), "", nil
	}
	return r.u.sudo(ctx, r.u.config, argv)
}

// restartServer restarts a supervised server and waits for it to return on the new build.
func (r *run) restartServer(ctx context.Context, p install.Process, built install.Build, since time.Time, i int) {
	r.say("Restarting icebath server " + fmt.Sprint(p.PID) + " via " + p.Supervisor.Said() + "...")
	if err := restart(ctx, p.Supervisor, false, r.sudo); err != nil {
		r.receipt.Processes[i].Outcome = "restart failed"
		r.receipt.ask(StepRestart, fmt.Sprintf("Failed to restart icebath server %d (%v). Run: %s", p.PID, err,
			restartCommand(p.Supervisor)))
		r.say(err.Error())
		return
	}
	if cameBack(ctx, r.id, p.Supervisor, built, since) {
		r.receipt.Processes[i].Outcome = "restarted on " + built.Shown()
		r.step(StepRestart, true, "icebath server is running "+built.Shown()+" under "+p.Supervisor.Said()+".")
		return
	}
	r.receipt.Processes[i].Outcome = "restart unconfirmed"
	r.receipt.owe(StepRestart, fmt.Sprintf("Requested restart of icebath server under %s, but %s was not detected running.",
		p.Supervisor.Said(), built.Shown()), "Run /doctor to check again, or run: "+restartCommand(p.Supervisor))
}
