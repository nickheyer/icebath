package kernel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/update"
)

// errFinished is the stop cause recorded when a server returns on its own rather than being asked to stop.
var errFinished = errors.New("icebath finished and is exiting")

// stopWatch arms a server's shutdown watchdog once, the moment the server starts to stop, and stands it down once teardown ran to
// completion. Arming records who asked the server to stop, and the watchdog dumps, records, and ends a stop that hangs past its leash (the
// run drain plus the shutdown grace). A window or command takes no stop forensics: the launch exit timers bound its stop.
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

// stopOrdered settles, once, a stop a termination signal began under the service manager that runs this server. The runner asks for it
// as the stop begins, before the chat apps are told about the stop, and serve asks again once the server stopped serving, which settles
// nothing twice. A restart the service manager ordered is marked a planned restart, so chats hear icebath is restarting and back. A
// signal it did not send while it keeps the server running, under a unit whose restart policy starts it again after the restart status,
// ends the process with that status rather than leaving it stopped. Without a service manager that can tell, an interrupt, or a stop
// the manager ordered, the process ends as asked with status 0. The answer is recorded as the exit reason.
func (p *Program) stopOrdered(ctx context.Context) {
	if ctx.Err() == nil || !termed(ctx) {
		return
	}
	p.ordered.Do(func() { p.settleStop(ctx) })
}

// settleStop asks the service manager whether it ordered the stop of ctx, within stopAsk, and acts on the answer.
func (p *Program) settleStop(ctx context.Context) {
	asked, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopAsk)
	defer cancel()
	switch update.Stopped(asked) {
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
