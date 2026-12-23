package kernel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// errFinished is the stop cause recorded when a server returns on its own rather than being asked to stop.
var errFinished = errors.New("icebath finished and is exiting")

// stopWatch arms a standalone server's shutdown watchdog once, the moment the server starts to stop, and stands it down once teardown ran
// to completion. Arming records who asked the server to stop, and the watchdog dumps, records, and ends a stop that hangs past its leash
// (the run drain plus the shutdown grace). An embedded server arms none: it may never end the program that runs it, so a stop of it that
// hangs past the leash is logged instead (Embedded.teardown).
type stopWatch struct {
	di   *diagnostics.Diagnostics
	kill func()
	mu   sync.Mutex
	// armed is set once the watchdog was armed or teardown finished, after which later stop requests arm nothing
	armed bool
	// disarm stands the armed watchdog down, nil until armed
	disarm func()
	// ended is set once teardown finished
	ended bool
}

// arm records why the server stops and arms the watchdog, unless it is already armed or teardown already finished. The record is written
// outside the lock.
func (w *stopWatch) arm(cause error) {
	w.mu.Lock()
	if w.armed {
		w.mu.Unlock()
		return
	}
	w.armed = true
	w.mu.Unlock()
	disarm := w.di.Stopping(cause, w.kill)
	w.mu.Lock()
	w.disarm = disarm
	ended := w.ended
	w.mu.Unlock()
	if ended {
		disarm()
	}
}

// stand stands the watchdog down after teardown finished. A teardown that panicked never reaches it, so the watchdog stays armed and
// forces the exit on its leash.
func (w *stopWatch) stand() {
	w.mu.Lock()
	w.ended, w.armed = true, true
	disarm := w.disarm
	w.mu.Unlock()
	if disarm != nil {
		disarm()
	}
}

// Exit reasons a serving process records when it ends itself on purpose, or as its service manager asked.
const (
	reasonRestart = "planned_restart"
	reasonIdle    = "idle_exit"
	reasonStop    = "planned_stop"
	reasonStray   = "stray_signal"
)

// stopAsk bounds asking the service manager whether it ordered a stop.
const stopAsk = 5 * time.Second

// termed reports whether the stop of ctx began with a termination signal.
func termed(ctx context.Context) bool {
	sig, ok := diagnostics.Signaled(context.Cause(ctx))
	return ok && sig == syscall.SIGTERM
}

// serviceStopped reports whether the Windows service manager requested shutdown.
func serviceStopped() bool {
	select {
	case <-proc.Stopping():
		return true
	default:
		return false
	}
}

// stopOrdered settles, once, a stop that a termination signal or Windows service stop began under the service manager running this server.
// The runner asks for it as the stop begins, before chat apps hear about the stop, and serve asks again after serving ends without settling
// twice. A restart the manager ordered, or a live update request sparing this server when the manager did not order a plain stop, marks the
// stop as a planned restart so chats hear icebath is restarting and back. A stray signal under a unit with a restart policy exits with the
// restart status so the manager starts the server again. Without a service manager that can answer, an interrupt, or a plain stop the
// manager ordered, the process ends with status 0. The answer is recorded as the exit reason.
func (p *Program) stopOrdered(ctx context.Context, here *install.Presence) {
	if ctx.Err() == nil {
		return
	}
	switch {
	case termed(ctx):
		p.ordered.Do(func() {
			asked, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopAsk)
			defer cancel()
			p.settleStop(update.Stopped(asked), here)
		})
	case serviceStopped():
		p.ordered.Do(func() {
			here.MarkUpdateRestart()
		})
	}
}

// settleStop acts on how the service manager answered about a termination signal and marks a live update restart unless the manager ordered
// a plain stop. It returns the settled stop kind.
func (p *Program) settleStop(stop update.Stop, here *install.Presence) update.Stop {
	switch stop {
	case update.StopRestart:
		log.Info().Msg("The service manager is restarting icebath")
		p.rn.Restarting()
		p.di.Exiting(0, reasonRestart)
	case update.StopOrdered:
		log.Info().Msg("The service manager is stopping icebath")
		p.di.Exiting(0, reasonStop)
	case update.StopStray:
		log.Warn().Msg("icebath received a termination signal its service manager did not send, so it exits with the restart status " +
			"and the service manager starts it again")
		p.exitCode.CompareAndSwap(0, launch.RestartExit)
		p.di.Exiting(launch.RestartExit, reasonStray)
	}
	if stop != update.StopOrdered {
		here.MarkUpdateRestart()
	}
	return stop
}

// exitStatus ends a serving process with a status its service manager or container acts on, such as a restart policy starting it again.
type exitStatus int

func (e exitStatus) Error() string {
	return "icebath stopped so that its service manager starts it again."
}

// ExitCode returns the status the process ends with.
func (e exitStatus) ExitCode() int {
	return int(e)
}

// heldExit ends a server its service manager started while another server holds its settings folder with install.HeldExit, the
// status every service definition icebath writes leaves stopped.
type heldExit struct{}

func (heldExit) Error() string {
	return "This server was started by a service manager, so it stays stopped until the server that holds the folder ends. " +
		"Stop that server, then start the service again."
}

// ExitCode returns the status the process ends with.
func (heldExit) ExitCode() int {
	return install.HeldExit
}

// exitWith stops this serving process so that it ends with code once teardown finished, for a restart the restart policy of its systemd
// unit or container carries out. The exit is recorded first, so a stop that hangs still shows why it began.
func (p *Program) exitWith(code int) {
	p.exitCode.Store(int32(code))
	p.di.Exiting(code, reasonRestart)
	p.end()
}

// idleEnd ends a serving process that had nothing to do, recording why so the next client tells it from a stop someone asked for.
func (p *Program) idleEnd(here *install.Presence) func(why string) {
	return func(why string) {
		p.di.Exiting(0, reasonIdle)
		if here == nil {
			p.end()
			return
		}
		here.End(why)
	}
}

// awake names what keeps an idle server from suspending its machine or exiting: a restart that waits, work in progress, work that starts
// a turn later such as a background delegation, and background commands a suspended machine would freeze. It is empty when there is none.
func (p *Program) awake() string {
	// A restart someone asked for that still waits for work goes ahead rather than being lost to an exit or a suspend.
	if _, waiting := p.up.Waiting(); waiting {
		return "a restart of this server is waiting"
	}
	for _, why := range []func() string{p.pr.Busy, p.pr.Awaited, p.pr.Backgrounded} {
		if said := why(); said != "" {
			return said
		}
	}
	return ""
}

// exitCause returns the stop cause for a server that returned err on its own.
func exitCause(err error) error {
	if err == nil {
		return errFinished
	}
	return fmt.Errorf("icebath is exiting after an error: %w", err)
}
