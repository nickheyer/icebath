package update

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// stepStart identifies the user action of starting again a server the update stopped, which no restart of the fleet discharges.
const stepStart = "start"

// Handover timings.
const (
	// endGrace is how long processes asked to exit get after the new binary is in place before they count as still running.
	endGrace = 30 * time.Second
	// forceKill is how long a process stopped by a forced update gets to run its own shutdown before it is killed.
	forceKill = 12 * time.Second
	// killSettle is how long a killed process gets to disappear before it counts as still running.
	killSettle = 5 * time.Second
	// forceAnswers is how long a forced update waits for the processes it stops to say what they were doing.
	forceAnswers = 3 * time.Second
	// noticeGrace is how long an update waits for live target processes to acknowledge Go or Off before removing the request.
	noticeGrace = 3 * time.Second
)

// handover coordinates restarting supervised servers and stopping incompatible processes during an update.
type handover struct {
	// Other installation processes and their requested handover actions.
	processes []install.Process
	wants     map[int]install.Want
	// stopping marks servers started by hand that end only so they do not keep running the old version (no supervisor brings them back).
	stopping map[int]bool
	// epoch is true when the new binary uses an incompatible data format.
	epoch bool
	// force stops processes at once instead of letting their active work finish.
	force bool
	// restarts is the Restart setting for this update: servers are brought onto the new binary, through their supervisor or by stopping.
	restarts bool
	// State for the current process: restart via supervisor or exit after update.
	restartSelf, endSelf bool
	// drift says why this server is not restarted: its service definition launches another program than the updated one.
	drift string
	self  install.Process
	asked *install.Asked
}

// handover determines the handover plan for all processes in the installation.
func (r *run) handover(ctx context.Context, built install.Build) *handover {
	h := &handover{wants: map[int]install.Want{}, stopping: map[int]bool{}, epoch: built.Epoch != r.plan.Build.Epoch, force: r.opts.Force}
	restarts := r.u.config.GetBool(updatesconfig.Restart) && !r.opts.NoRestart
	h.restarts = restarts
	if here := r.u.presence(); here != nil {
		h.self = here.Self()
	} else {
		// A process that registered no presence is never taken for a server the update may stop or restart.
		h.self = install.Process{PID: os.Getpid(), Purpose: install.Embedded}
	}
	h.restartSelf = restarts && h.self.Purpose == install.Server && h.self.Supervisor.Kind != ""
	h.endSelf = h.epoch && !h.restartSelf && h.self.Purpose != install.Embedded
	for _, p := range install.OfInstall(install.Processes(), r.id) {
		if p.PID == h.self.PID {
			continue
		}
		h.processes = append(h.processes, p)
		want, stopping := h.want(p, func() string { return r.u.drifted(ctx, p.Supervisor, r.plan.Install) })
		h.wants[p.PID] = want
		if stopping {
			h.stopping[p.PID] = true
		}
	}
	return h
}

// want decides what the update asks of p, another process of the installation, and reports whether p is a server started by hand that
// stops so it does not keep running the old version. drift says why the service definition of p launches another program than the
// updated one, and is read only for a supervised server the update would otherwise ask to restart itself.
func (h *handover) want(p install.Process, drift func() string) (install.Want, bool) {
	supervised := p.Purpose == install.Server && p.Supervisor.Kind != ""
	switch {
	case p.Purpose == install.Embedded:
		// A program that runs an icebath server in its own process is told and never stopped or restarted: whoever runs it restarts it.
		return install.Notice, false
	case h.restarts && supervised && !h.force && !h.epoch && drift() == "":
		// A supervised server restarts itself through its own service manager once its active work finishes, so no reply or run is cut
		// off. A forced update, or one whose data format the server cannot keep running with, restarts it from outside at once, and one
		// whose definition launches another program is left running and reported.
		return install.Restart, false
	case h.restarts && supervised:
		return install.Spare, false
	case h.epoch:
		return install.End, false
	case h.restarts && p.Purpose == install.Server:
		// A server started by hand cannot be brought back on the new binary, so it finishes its work and stops instead of serving the old
		// version, and the receipt asks for it to be started again. One still busy when the update goes ahead holds the stop itself and
		// takes it at its first idle moment, so no reply or run is cut off. A forced update stops it at once.
		if h.force {
			return install.End, true
		}
		return install.Idle, true
	}
	return install.Notice, false
}

// ending returns processes that the update will ask to exit, at once or at their first idle moment.
func (h *handover) ending() []install.Process {
	var out []install.Process
	for _, p := range h.processes {
		if want := h.wants[p.PID]; want == install.End || want == install.Idle {
			out = append(out, p)
		}
	}
	return out
}

// stopsSelf reports whether this process is a server started by hand that the update stops instead of leaving it on the old binary,
// because no service manager would start it again on the new one.
func (h *handover) stopsSelf() bool {
	return h.restarts && h.self.Purpose == install.Server && h.self.Supervisor.Kind == "" && !h.endSelf
}

// closing returns processes that exit because the new data format is incompatible with their build.
func (h *handover) closing() []install.Process {
	return slices.DeleteFunc(h.ending(), func(p install.Process) bool { return h.stopping[p.PID] })
}

// question returns a confirmation prompt when the update will close processes because of an incompatible data format.
func (h *handover) question(version string) string {
	closing := h.closing()
	if len(closing) == 0 && !h.endSelf {
		return ""
	}
	var named []string
	for _, p := range closing {
		named = append(named, processSaid(p))
	}
	if h.endSelf {
		named = append(named, "this "+purposeSaid(h.self.Purpose))
	}
	when := "after active work finishes"
	if h.force {
		when = "at once, interrupting active work,"
	}
	return fmt.Sprintf("icebath %s uses an incompatible data format, so %s will close %s and run %s on next startup.", version,
		strs.And(named), when, version)
}

// processSaid formats a process label for user-facing messages, in lower case: "icebath server 4242 on work", or "program 4242 with an
// embedded icebath server" for a program that runs an icebath server in its own process.
func processSaid(p install.Process) string {
	said := purposeSaid(p.Purpose) + " " + fmt.Sprint(p.PID)
	if p.Purpose == install.Embedded {
		said = "program " + fmt.Sprint(p.PID) + " with an embedded icebath server"
	}
	if p.Profile != "" {
		said += " on " + p.Profile
	}
	return said
}

// purposeSaid names a process purpose for user-facing messages, in lower case.
func purposeSaid(purpose install.Purpose) string {
	switch purpose {
	case install.Server:
		return "icebath server"
	case install.Embedded:
		return "program with an embedded icebath server"
	}
	return "icebath process"
}

// embeds reports whether the update tells a program that runs an icebath server in its own process.
func (h *handover) embeds() bool {
	return slices.ContainsFunc(h.processes, func(p install.Process) bool { return p.Purpose == install.Embedded })
}

// noticed reports whether the update tells an icebath server without stopping or restarting it, so that server runs the old version
// until it is restarted.
func (h *handover) noticed() bool {
	return slices.ContainsFunc(h.processes, func(p install.Process) bool {
		return p.Purpose == install.Server && h.wants[p.PID] == install.Notice
	})
}

// ask notifies other processes of the pending update and waits for the processes asked to exit to finish their active work, or with
// force only long enough to learn what each one is interrupted in.
func (r *run) ask(ctx context.Context, h *handover, version string) error {
	if len(h.processes) == 0 {
		return nil
	}
	here := r.u.presence()
	if here == nil {
		return nil
	}
	wait := r.u.config.GetDuration(updatesconfig.Drain)
	if h.force {
		wait = 0
	}
	until := time.Now().Add(wait)
	coming := "Updating icebath to " + version + " from " + processSaid(install.Process{PID: h.self.PID, Purpose: h.self.Purpose}) + "."
	finish := "after its current work finishes"
	if h.force {
		finish = "now, interrupting its current work,"
	}
	if len(h.closing()) > 0 {
		coming += " This process will exit " + finish + " because " + version + " uses an incompatible data format."
	} else if len(h.ending()) > 0 {
		coming += " Servers started by hand stop " + strings.TrimSuffix(finish, ",") + " so they do not keep running the old version. " +
			"Start them again to run " + version + "."
	}
	asked, err := here.Asking(install.Ask{Reason: install.Updating, Install: r.id, Want: install.Notice, Wants: h.wants, Until: until,
		Coming: coming})
	if err != nil {
		return err
	}
	h.asked = asked
	r.edit(func(rec *Receipt) {
		for _, p := range h.processes {
			rec.Processes = append(rec.Processes, Handed{PID: p.PID, Purpose: string(p.Purpose), Profile: p.Profile,
				Supervisor: p.Supervisor.Said(), Want: string(h.wants[p.PID])})
		}
	})
	ending := h.ending()
	if len(ending) == 0 {
		return ctx.Err()
	}
	if h.force {
		r.say("Stopping " + strs.Count(len(ending), "other icebath process") + " now because the update was forced...")
		answers, cancel := context.WithTimeout(ctx, forceAnswers)
		defer cancel()
		acks := asked.Wait(answers)
		for _, p := range ending {
			doing := ""
			if i := slices.IndexFunc(acks, func(a install.Ack) bool { return a.PID == p.PID }); i >= 0 {
				r.answered(acks[i])
				doing = acks[i].Doing
			}
			if doing == "" {
				r.say(strs.Capital(processSaid(p)) + " stops now with no active work reported.")
			} else {
				r.say(strs.Capital(processSaid(p)) + " stops now, interrupting: " + doing + ".")
			}
		}
		return ctx.Err()
	}
	r.say(fmt.Sprintf("Waiting up to %[2]s for %[1]s to finish active work...", strs.Count(len(ending), "other icebath process"),
		strs.Span(time.Until(until).Round(time.Second))))
	for _, ack := range asked.Wait(ctx) {
		r.answered(ack)
		switch {
		case ack.State != install.Busy:
		case h.wants[ack.PID] == install.Idle:
			r.say(fmt.Sprintf("Process %d is still busy (%s), so it stops once that work finishes.", ack.PID, ack.Doing))
		case h.wants[ack.PID] == install.Restart:
			r.say(fmt.Sprintf("icebath server %d is busy (%s), so it restarts on the new version once that work finishes.", ack.PID,
				ack.Doing))
		default:
			r.say(fmt.Sprintf("Process %d is still busy (%s) and will exit immediately.", ack.PID, ack.Doing))
		}
	}
	return ctx.Err()
}

// answered records an acknowledgment from another process.
func (r *run) answered(ack install.Ack) {
	r.edit(func(rec *Receipt) {
		for i := range rec.Processes {
			if rec.Processes[i].PID == ack.PID {
				rec.Processes[i].Answer = ack.State
			}
		}
	})
}

// setProcessOutcome sets Outcome on the receipt entry matching pid and optionally records an action or owed followup.
func (r *run) setProcessOutcome(pid int, ifEmpty bool, outcome string, fn func(*Receipt)) {
	r.edit(func(rec *Receipt) {
		for i := range rec.Processes {
			if rec.Processes[i].PID == pid {
				if !ifEmpty || rec.Processes[i].Outcome == "" {
					rec.Processes[i].Outcome = outcome
				}
				break
			}
		}
		if fn != nil {
			fn(rec)
		}
	})
}

// handOver notifies processes that the new binary is in place, waits for exiting processes (killing them after a short bound when the
// update was forced), and restarts supervised servers.
func (r *run) handOver(ctx context.Context, h *handover, built install.Build, since time.Time) {
	if h.asked == nil {
		return
	}
	words := "icebath updated to " + built.Shown() + " from " + processSaid(install.Process{PID: h.self.PID, Purpose: h.self.Purpose}) +
		"."
	switch {
	case h.epoch:
		words += " Its data format changed, so icebath servers on the old version stop, and one started by hand must be started again " +
			"to run " + built.Shown() + "."
	case len(h.stopping) > 0:
		when := "once their active work finishes"
		if h.force {
			when = "now"
		}
		words += " Servers started by hand stop " + when + " so they do not keep running the old version. Start them again to run " +
			built.Shown() + "."
	case h.noticed():
		words += " Restart the icebath server to run the new version."
	}
	if h.embeds() {
		words += " A program with an embedded icebath server keeps running until whoever runs it restarts it."
	}
	// A server that restarts itself does so from the definition its service manager holds, so the definition is rewritten before Go.
	for _, p := range h.processes {
		if h.wants[p.PID] != install.Restart {
			continue
		}
		if line, err := r.u.refresh(ctx, p.Supervisor, r.plan.Install.Program); err != nil {
			r.edit(func(rec *Receipt) {
				rec.owe("launch_files", err.Error(), "The next update or /update restart rewrites it.")
			})
			r.say(err.Error())
		} else if line != "" {
			r.step("launch_files", true, line)
		}
	}
	if err := h.asked.Go(words); err != nil {
		r.say("Failed to notify other processes of update completion: " + err.Error())
	}
	defer h.asked.Close()
	h.asked.WaitNoticed(ctx, noticeGrace)
	ending := h.ending()
	grace := endGrace
	if h.force {
		grace = forceKill
	}
	r.awaitGone(ctx, h, ending, grace)
	if h.force {
		r.kill(ctx, h, ending)
	}
	ended := h.asked.Gone()
	processes := r.snapshot().Processes
	for _, handed := range processes {
		p := install.Process{PID: handed.PID}
		for _, known := range h.processes {
			if known.PID == handed.PID {
				p = known
			}
		}
		exited := slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID })
		draining := false
		if ack, ok := h.asked.Ack(p); ok && !exited && h.wants[p.PID] == install.Idle {
			draining = ack.State == install.Draining
		}
		switch h.wants[p.PID] {
		case install.End, install.Idle:
			switch {
			case exited && h.stopping[p.PID]:
				r.setProcessOutcome(p.PID, true, "stopped", func(rec *Receipt) {
					rec.ask(stepStart, fmt.Sprintf("%s was started by hand and stopped so it does not keep running %s. Start the icebath "+
						"server again to run %s.", strs.Capital(processSaid(p)), p.Build.Shown(), built.Shown()))
				})
			case draining:
				// The server holds the stop itself and takes it at its first idle moment, after the update has finished.
				r.setProcessOutcome(p.PID, false, "stops once its work finishes", func(rec *Receipt) {
					rec.ask(stepStart, fmt.Sprintf("%s was started by hand and stops once its active work finishes, so it does not keep "+
						"running %s. Start the icebath server again to run %s.", strs.Capital(processSaid(p)), p.Build.Shown(),
						built.Shown()))
				})
			case exited:
				r.setProcessOutcome(p.PID, true, "closed", nil)
			default:
				r.setProcessOutcome(p.PID, false, "still running old version", func(rec *Receipt) {
					rec.ask(StepRestart, fmt.Sprintf("%s did not exit and is still running the old version until restarted.",
						strs.Capital(processSaid(p))))
				})
			}
		case install.Notice:
			r.setProcessOutcome(p.PID, false, "notified", func(rec *Receipt) {
				switch p.Purpose {
				case install.Server:
					rec.ask(StepRestart, fmt.Sprintf("icebath server %d is running the old version until restarted.", p.PID))
				case install.Embedded:
					rec.ask(StepRestart, fmt.Sprintf("Process %d is a program with an embedded icebath server that must be restarted by "+
						"whoever runs it.", p.PID))
				}
			})
		case install.Spare:
			r.restartServer(ctx, p, built, since)
		case install.Restart:
			r.restartIdle(ctx, h, p, built, since)
		}
	}
}

// awaitGone waits up to grace for the processes in ending to exit, watching the registry each half second. A server that holds its
// own stop until its active work finishes counts as settled, because the update does not wait for that work.
func (r *run) awaitGone(ctx context.Context, h *handover, ending []install.Process, grace time.Duration) {
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	settled := func() bool {
		ended := h.asked.Gone()
		for _, p := range ending {
			if slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID }) {
				continue
			}
			if ack, ok := h.asked.Ack(p); !ok || h.wants[p.PID] != install.Idle || ack.State != install.Draining {
				return false
			}
		}
		return true
	}
	for !settled() {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// kill ends the processes of a forced update that are still alive after their own shutdown had its chance. A process whose start time
// no longer matches its registry record is another program that reused the PID and is never signaled.
func (r *run) kill(ctx context.Context, h *handover, ending []install.Process) {
	ended := h.asked.Gone()
	var killed []install.Process
	for _, p := range ending {
		if slices.ContainsFunc(ended, func(e install.Process) bool { return e.PID == p.PID }) {
			continue
		}
		started, known := proc.StartTime(p.PID)
		if p.Start == 0 || !known || started != p.Start {
			r.say(fmt.Sprintf("%s is still stopping and could not be identified safely, so it was not killed.", strs.Capital(processSaid(p))))
			continue
		}
		r.say(fmt.Sprintf("%s is still stopping %s after the stop, so it is being killed.", strs.Capital(processSaid(p)), strs.Span(forceKill)))
		// Read while the process lives: its record names the background processes its own shutdown would have stopped.
		children := r.children(p)
		found, err := os.FindProcess(p.PID)
		if err == nil {
			err = found.Kill()
		}
		if err != nil {
			r.say(fmt.Sprintf("Failed to kill %s: %v", processSaid(p), err))
			continue
		}
		r.setProcessOutcome(p.PID, false, "killed", nil)
		killed = append(killed, p)
		if stopped, left := r.sweep(children); stopped > 0 || left > 0 {
			said := fmt.Sprintf("Also stopped %s that %s left behind.", strs.Count(stopped, "background process"), processSaid(p))
			if left > 0 {
				said += fmt.Sprintf(" %s still running after the stop.", strs.Count(left, "background process"))
			}
			r.say(said)
		}
	}
	if len(killed) > 0 {
		r.awaitGone(ctx, h, killed, killSettle)
	}
}

// children returns the background processes the registry records as started by p.
func (r *run) children(p install.Process) []processes.Child {
	for _, rec := range processes.List(p.Settings) {
		if rec.PID == p.PID {
			return rec.Children
		}
	}
	return nil
}

// sweep stops the recorded background processes of a killed process that still run as themselves (a reused PID is never signaled),
// and returns how many stopped and how many are still running.
func (r *run) sweep(children []processes.Child) (int, int) {
	r.u.mu.Lock()
	stop := r.u.terminate
	r.u.mu.Unlock()
	if stop == nil {
		return 0, 0
	}
	stopped, left := 0, 0
	ours := func(c processes.Child) bool {
		started, known := proc.StartTime(c.PID)
		return c.PID > 0 && c.Start != 0 && known && started == c.Start
	}
	for _, child := range children {
		if !ours(child) {
			continue
		}
		stop(r.u.config, child.PID, child.Start, true)
		if ours(child) {
			left++
		} else {
			stopped++
		}
	}
	return stopped, left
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

// restartIdle follows a supervised server that was asked to restart itself through its own service manager once its active work
// finishes: it waits for the server to come back on built. A server still finishing its work holds the restart and takes it at its first
// idle moment, which the receipt records as pending, and one that could not take the restart itself is restarted from outside.
func (r *run) restartIdle(ctx context.Context, h *handover, p install.Process, built install.Build, since time.Time) {
	ack, ok := h.asked.Ack(p)
	for wait := time.Now().Add(restartAnswer); (!ok || ack.State == install.Busy || ack.State == install.Ready) && time.Now().Before(wait); {
		if pause(ctx, restartAnswer/10) != nil {
			break
		}
		ack, ok = h.asked.Ack(p)
	}
	if !ok || ack.State != install.Restarts {
		r.restartServer(ctx, p, built, since)
		return
	}
	in := r.plan.Install
	r.say("icebath server " + fmt.Sprint(p.PID) + " restarts itself via " + p.Supervisor.Said() + " once its active work finishes...")
	if cameBack(ctx, r.id, p.Supervisor, built, since, in.Checkout) {
		r.setProcessOutcome(p.PID, false, "restarted on "+built.Shown(), nil)
		r.step(StepRestart, true, "icebath server is running "+built.Shown()+" under "+p.Supervisor.Said()+".")
		return
	}
	if p.Live() {
		r.setProcessOutcome(p.PID, false, "restarts once its work finishes", func(rec *Receipt) {
			rec.owe(StepRestart, fmt.Sprintf("icebath server %d is still finishing its work and restarts on %s under %s once it is done.",
				p.PID, built.Shown(), p.Supervisor.Said()), "Run /update restart to restart it now, which interrupts that work.")
		})
		return
	}
	r.setProcessOutcome(p.PID, false, "restart unconfirmed", func(rec *Receipt) {
		rec.owe(StepRestart, fmt.Sprintf("icebath server %d stopped for its restart, but %s was not detected running under %s.", p.PID,
			built.Shown(), p.Supervisor.Said()), "Run /update restart to try again, or run: "+restartCommand(p.Supervisor))
	})
}

// restartAnswer bounds the wait for a supervised server to take the restart it was asked for.
const restartAnswer = 5 * time.Second

// restartServer restarts a supervised server and waits for it to return on the new build. A server whose service definition launches
// another program is left running and reported, and a server that still runs the old build after the restart gets one more restart.
func (r *run) restartServer(ctx context.Context, p install.Process, built install.Build, since time.Time) {
	in := r.plan.Install
	if line, err := r.u.refresh(ctx, p.Supervisor, in.Program); err != nil {
		r.edit(func(rec *Receipt) {
			rec.owe("launch_files", err.Error(), "The next update or /update restart rewrites it.")
		})
		r.say(err.Error())
	} else if line != "" {
		r.step("launch_files", true, line)
	}
	if drift := r.u.drifted(ctx, p.Supervisor, in); drift != "" {
		r.setProcessOutcome(p.PID, false, "left running", func(rec *Receipt) {
			rec.ask(StepRestart, drift)
		})
		r.say(drift)
		return
	}
	r.say("Restarting icebath server " + fmt.Sprint(p.PID) + " via " + p.Supervisor.Said() + "...")
	if err := r.u.restartOther(ctx, p, built, in.Checkout); err != nil {
		r.setProcessOutcome(p.PID, false, "restart failed", func(rec *Receipt) {
			rec.ask(StepRestart, fmt.Sprintf("Failed to restart icebath server %d (%v). Run: %s", p.PID, err,
				restartCommand(p.Supervisor)))
		})
		r.say(err.Error())
		return
	}
	if cameBack(ctx, r.id, p.Supervisor, built, since, in.Checkout) {
		r.setProcessOutcome(p.PID, false, "restarted on "+built.Shown(), nil)
		r.step(StepRestart, true, "icebath server is running "+built.Shown()+" under "+p.Supervisor.Said()+".")
		return
	}
	if p.Live() {
		// The old process outlived its restart, so it still serves the previous build: restart it once more before giving up.
		r.say("icebath server " + fmt.Sprint(p.PID) + " still runs the old version, so it is being restarted again...")
		again := time.Now()
		if err := r.u.restartOther(ctx, p, built, in.Checkout); err == nil && cameBack(ctx, r.id, p.Supervisor, built, again, in.Checkout) {
			r.setProcessOutcome(p.PID, false, "restarted on "+built.Shown(), nil)
			r.step(StepRestart, true, "icebath server is running "+built.Shown()+" under "+p.Supervisor.Said()+" after a second restart.")
			return
		}
	}
	r.setProcessOutcome(p.PID, false, "restart unconfirmed", func(rec *Receipt) {
		rec.owe(StepRestart, fmt.Sprintf("Requested restart of icebath server under %s, but %s was not detected running.",
			p.Supervisor.Said(), built.Shown()), "Run /update restart to try again, or run: "+restartCommand(p.Supervisor))
	})
}
