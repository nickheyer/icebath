package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// endGrace is how long a server asked to stop may take to finish the work it has under way before it is told to go.
	endGrace = 30 * time.Second
	// goneWait is how long a server that was told to go may take to exit before it is ended by force.
	goneWait = 20 * time.Second
	// killedWait is how long a server ended by force may take to be gone.
	killedWait = 5 * time.Second
	// retireGrace and retireGone are the shorter grace and wait a server an older icebath left running gets, as a client waits for it to
	// be replaced.
	retireGrace = 10 * time.Second
	retireGone  = 10 * time.Second
	// ownStopDelay is how long this process waits before it asks its own service manager to stop or restart it, so the answer to the
	// request reaches the client first.
	ownStopDelay = 500 * time.Millisecond
)

// Codes of a Refusal that concern the server process itself.
const (
	// No service is installed for the settings folder.
	ServiceAbsent = "service_absent"
	// A server that no service manager supervises holds the settings folder.
	ServerUnmanaged = "server_unmanaged"
	// The server to replace runs from another icebath installation.
	OwnerForeign = "foreign_install"
	// The server to replace could not be matched to one live icebath server process.
	OwnerUnverified = "owner_unverified"
	// The server to replace did not exit.
	OwnerStayed = "owner_did_not_exit"
	// The server runs work that stopping or restarting it would interrupt.
	LiveWork = "live_work"
	// A declarative configuration of this computer declares the icebath service, which icebath leaves to it.
	ServiceManaged = "service_managed"
)

// reportWait bounds how long the server of the folder, when it is another process, gets to say what it is running.
const reportWait = 2 * time.Second

// ManagedBy returns the system that declares icebath on this computer, such as NixOS or Home Manager, whose configuration writes the
// icebath service, or empty when icebath installs the service itself.
func ManagedBy() string {
	if d, ok := config.Declared(); ok {
		return d.By
	}
	return ""
}

// managed refuses installing a service icebath writes where a declarative configuration declares icebath: that configuration writes
// the service, and a second definition for the same settings folder would fight it.
func managed() error {
	d, ok := config.Declared()
	if !ok {
		return nil
	}
	said := d.By + " declares icebath on this computer and writes its service, so icebath does not install one of its own."
	switch {
	case d.Enable != "" && d.Apply != "":
		said += " Turn the service on with " + d.Enable + " in the " + d.By + " configuration and run " + d.Apply + "."
	case d.Enable != "":
		said += " Turn the service on with " + d.Enable + " in the " + d.By + " configuration."
	}
	return refused(ServiceManaged, said)
}

// Working says what the server of the settings folder is running now, which stopping or restarting it interrupts: work in progress,
// and work that starts a turn later, such as a background delegation. It is empty when the server is idle, does not run, or another
// process serves the folder and does not answer within a moment.
func (d *Daemon) Working(ctx context.Context) string {
	server, live := d.Server()
	if !live {
		return ""
	}
	presence := d.here()
	if server.PID == os.Getpid() {
		d.mu.Lock()
		holding := d.holding
		d.mu.Unlock()
		if holding != nil {
			return holding()
		}
		return presence.Doing()
	}
	if presence == nil {
		return ""
	}
	asked, err := presence.Asking(Ask{Reason: Stopping, Settings: server.Settings, Want: Spare, Wants: map[int]Want{server.PID: Report},
		Until: time.Now().Add(reportWait)})
	if err != nil {
		return ""
	}
	defer asked.Close()
	asked.Wait(ctx)
	if ack, ok := asked.Ack(server); ok {
		return ack.Doing
	}
	return ""
}

// Interrupts refuses stopping or restarting the server of the settings folder while it runs work the stop would cut off, and names
// that work. restart says which of the two is asked. It returns nil when the server is idle or does not run.
func (d *Daemon) Interrupts(ctx context.Context, restart bool) error {
	doing := strings.TrimSpace(d.Working(ctx))
	if doing == "" {
		return nil
	}
	act, verb := "Stopping", "stop"
	if restart {
		act, verb = "Restarting", "restart"
	}
	return refused(LiveWork, act+" the icebath server now would interrupt its work under way. "+doing+" Let that work finish, or "+verb+
		" the server anyway, which interrupts it.")
}

// Daemon manages the OS service that keeps the icebath server running for one settings folder, and stops the folder's server on request.
type Daemon struct {
	dir string
	mu  sync.Mutex
	// presence is this process's registry entry, through which another server is asked to stop.
	presence *Presence
	// restarting marks the coming stop of this process as a planned restart.
	restarting func()
	// needs returns how long a stop of the server needs, which the service definitions of the folder allow, or nil for defaultStop.
	needs func() time.Duration
	// holding says what work of this server a stop or restart would cut off, or nil to ask the registry entry.
	holding func() string
}

// Holding hands the daemon what says which work of this server a stop or restart would cut off: work in progress and work that starts a
// turn later, empty when there is none. It is the work a restart of this server waits for.
func (d *Daemon) Holding(work func() string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.holding = work
}

// Needs hands the daemon how long a stop of the server needs: the drain of its work and the teardown after it. Every service definition
// the daemon writes lets the server stop that long before its service manager kills it.
func (d *Daemon) Needs(stop func() time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.needs = stop
}

// budget returns how long the service definitions of the folder let the server stop.
func (d *Daemon) budget() time.Duration {
	d.mu.Lock()
	needs := d.needs
	d.mu.Unlock()
	if needs == nil {
		return defaultStop
	}
	return max(needs(), time.Second)
}

// Refresh is install.Refresh for a server under sup, with the stop budget of this server's settings when sup runs the server of the
// daemon's own settings folder.
func (d *Daemon) Refresh(ctx context.Context, sup Supervisor, program string) (bool, error) {
	stop := time.Duration(0)
	for _, process := range OfSettings(Processes(), d.dir) {
		if process.Purpose == Server && process.Supervisor == sup {
			stop = d.budget()
		}
	}
	return refresh(ctx, sup, program, stop)
}

// RefreshFolder is install.RefreshFolder for the daemon's own settings folder, with the stop budget of this server's settings.
func (d *Daemon) RefreshFolder(ctx context.Context, program string) (Supervisor, bool, error) {
	return refreshFolder(ctx, d.dir, program, d.budget())
}

// NewDaemon returns the daemon for the settings folder dir.
func NewDaemon(dir string) *Daemon {
	return &Daemon{dir: dir}
}

// Dir returns the settings folder the daemon manages the service of.
func (d *Daemon) Dir() string {
	return d.dir
}

// Present hands the daemon this process's registry entry.
func (d *Daemon) Present(p *Presence) {
	d.mu.Lock()
	d.presence = p
	d.mu.Unlock()
	p.Restarts(d.mark)
}

// Restarting sets the function that marks the coming stop of this process as a planned restart.
func (d *Daemon) Restarting(mark func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restarting = mark
}

// mark marks the coming stop of this process as a planned restart.
func (d *Daemon) mark() {
	d.mu.Lock()
	mark := d.restarting
	d.mu.Unlock()
	if mark != nil {
		mark()
	}
}

// here returns this process's registry entry, or nil before it registered.
func (d *Daemon) here() *Presence {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.presence
}

// Server returns the live icebath server process of the settings folder, from the process registry.
func (d *Daemon) Server() (Process, bool) {
	for _, process := range OfSettings(Processes(), d.dir) {
		if process.Purpose == Server {
			return process, true
		}
	}
	return Process{}, false
}

// Serving reports whether this process is the server of the settings folder.
func (d *Daemon) Serving() bool {
	server, live := d.Server()
	return live && server.PID == os.Getpid()
}

// SessionZero reports whether this process runs elevated in Windows session 0, as a service or an administrator's remote sign-in does.
// A server it serves is out of reach of the account's ordinary windows.
func SessionZero() bool {
	session, ok := proc.WindowsSession()
	return ok && session == 0 && fsx.Elevated()
}

// Standing is what is known about the background service of a settings folder.
type Standing struct {
	// Backend is the service manager an install would use, or empty with Unavailable saying why none can be used.
	Backend, Unavailable string
	// Unit is the installed service, when Installed is set.
	Unit      Unit
	Installed bool
	// Refusal says why the installed service cannot be used, or nil.
	Refusal *Refusal
	// Server is the live server process of the folder, when Live is set. Serving reports that it is this process.
	Server        Process
	Live, Serving bool
	// Managed names the system that declares icebath on this computer and writes its service, empty when icebath installs it.
	Managed string
	// Notes are advice in sentences.
	Notes []string
}

// Look reports the background service of the settings folder without changing anything.
func (d *Daemon) Look(ctx context.Context) Standing {
	var standing Standing
	standing.Backend, standing.Unavailable = Backend()
	unit, has, err := UnitOf(ctx, d.dir)
	standing.Unit, standing.Installed = unit, has
	if err != nil {
		refusal, ok := errors.AsType[*Refusal](err)
		if !ok {
			refusal = refused(ManagerUnavailable, "The service manager could not be asked about the icebath server service: "+err.Error()+".")
		}
		standing.Refusal = refusal
	}
	standing.Server, standing.Live = d.Server()
	standing.Serving = standing.Live && standing.Server.PID == os.Getpid()
	standing.Managed = ManagedBy()
	// The service manager may have refused the service in a way only a mark left at the time remembers.
	standing.Notes = append(standing.Notes, remembered(d.dir)...)
	if !has {
		if standing.Managed != "" {
			standing.Notes = append(standing.Notes, managed().Error())
		}
		if standing.Live && standing.Server.Supervisor.Kind == "" {
			standing.Notes = append(standing.Notes, "An icebath server started by hand serves this settings folder. It stops when the "+
				"program that started it ends it or this computer restarts.")
		}
		return standing
	}
	if argued := unit.argued(); argued != "" {
		standing.Notes = append(standing.Notes, argued)
	}
	if unit.Stale() {
		here, _ := starter()
		standing.Notes = append(standing.Notes, "The service starts "+unit.Program+", and this icebath is "+here+". Install the service "+
			"again to point it at this icebath.")
	}
	switch {
	case unit.State == UnitFailed:
		note := "The last run of the service failed. " + unit.logs() + " Start the service again once the cause is fixed."
		if tail := unit.Tail(ctx); tail != "" {
			note = "The last run of the service failed. It printed:\n" + tail + "\nStart the service again once the cause is fixed."
		}
		standing.Notes = append(standing.Notes, note)
	case standing.Live && !unit.runs(standing.Server):
		standing.Notes = append(standing.Notes, "An icebath server started outside the service serves this settings folder now. The service "+
			"takes over once that server stops.")
	}
	if unit.outdated {
		standing.Notes = append(standing.Notes, capital(unit.Said())+" still holds an earlier definition of the service than "+unit.File+
			", which it takes when the service restarts. Restart the service to run the new one.")
	}
	if unit.Kind == Task && unit.Scope == StartupScope {
		standing.Notes = append(standing.Notes, "The Startup folder starts the icebath server of this account when you sign in, because "+
			"Windows refused a scheduled task or would start it with administrator rights this account lacks. Nothing can start it between "+
			"sign-ins: sign out and in again, or start the program icebath yourself.")
	}
	standing.Notes = append(standing.Notes, advice(unit)...)
	switch {
	case unit.Manual:
		standing.Notes = append(standing.Notes, "The service runs only when started, never at sign-in or boot.")
	case !unit.Enabled:
		standing.Notes = append(standing.Notes, "The service is turned off, so it does not start by itself.")
	}
	if unit.Enabled && !unit.Lingers && unit.Kind == Systemd {
		standing.Notes = append(standing.Notes, "The service stops when you sign out. Install it again and ask for boot to keep it running.")
	}
	return standing
}

// runs reports whether the service manager of u supervises the process.
func (u Unit) runs(process Process) bool {
	return process.Supervisor.Kind == u.Kind && process.Supervisor.Name == u.Name
}

// logs says where the service manager keeps what the service printed.
func (u Unit) logs() string {
	switch u.Kind {
	case Systemd:
		if u.Scope == "user" {
			return "Read what it printed with journalctl --user -u " + u.Name + " -n 50."
		}
		return "Read what it printed with journalctl -u " + u.Name + " -n 50."
	case Launchd:
		if u.printed != "" {
			return "Read what it printed in " + u.printed + "."
		}
		return "Read what it printed in the log files its property list names."
	}
	return "Read what happened in the logs folder of the settings folder."
}

// Install writes the service definition for this icebath and the settings folder, turns it on at sign-in and, when start is set and
// nothing serves the folder, starts it. boot also keeps it running while nobody is signed in, where the service manager allows it.
// manual leaves it off at sign-in and boot instead, so it runs only when started.
func (d *Daemon) Install(ctx context.Context, start, boot, manual bool) (Unit, []string, error) {
	if err := managed(); err != nil {
		return Unit{}, nil, err
	}
	before, had, _ := UnitOf(ctx, d.dir)
	var beforeBytes []byte
	var hadFile bool
	if had && before.File != "" {
		beforeBytes, hadFile = readDefinition(before.File)
	}
	unit, lines, err := Enroll(ctx, d.dir, boot, manual, d.budget())
	if err != nil {
		return unit, lines, err
	}
	if proc.WSL() {
		lines = append(lines, "WSL stops this distribution, and the service with it, when Windows restarts or wsl --shutdown runs. It "+
			"starts again the next time the distribution starts.")
	}
	server, live := d.Server()
	switch {
	case live && unit.runs(server):
		unit.State = UnitRunning
		afterBytes, hasFile := readDefinition(unit.File)
		changed := had && (before.File != unit.File || hadFile && hasFile && !bytes.Equal(beforeBytes, afterBytes))
		if had && before.Stale() || changed || unit.Outdated() {
			said := capital(unit.Said())
			if said == "" {
				said = "The running service"
			}
			lines = append(lines, said+" still uses the old definition. Restart the service to use the new definition.")
		}
	case live:
		lines = append(lines, "An icebath server started outside the service serves this settings folder now (process "+
			strconv.Itoa(server.PID)+"). The service takes over once that server stops.")
	case start:
		os.Remove(filepath.Join(d.dir, stopMark))
		since := time.Now()
		if err := unit.Start(ctx); err != nil {
			return unit, lines, err
		}
		unit.State = UnitStarting
		started, said, err := d.started(ctx, unit, since, "Asked "+unit.Said()+" to start.")
		if err != nil {
			return started, lines, err
		}
		unit, lines = started, append(lines, said...)
	default:
		if unit.Outdated() {
			said := capital(unit.Said())
			if said == "" {
				said = "The service"
			}
			lines = append(lines, said+" still has the old definition loaded and applies the new definition on the next start or restart.")
		}
		lines = append(lines, "The service is installed and not started.")
	}
	return unit, lines, nil
}

// unit returns the installed service of the folder, or a Refusal when none is installed or it cannot be used.
func (d *Daemon) unit(ctx context.Context) (Unit, error) {
	unit, has, err := UnitOf(ctx, d.dir)
	switch {
	case err != nil:
		return unit, err
	case !has:
		return unit, refused(ServiceAbsent, "No background service is installed for this settings folder. Install it first.")
	}
	return unit, nil
}

// current rewrites the definition icebath wrote for the folder when this build writes it differently, before the service manager starts
// the server from it, as a release can change the definition and a moved program leaves the old path in it. It returns the unit as the
// service manager holds it then, and a line when it rewrote the definition. A definition icebath did not write, or one that starts
// another installation, is used as it is.
func (d *Daemon) current(ctx context.Context, unit Unit) (Unit, []string, error) {
	exe, err := starter()
	if err != nil {
		// A program that runs an icebath server in its own process and finds no icebath program uses the definition as it is.
		return unit, nil, nil
	}
	changed, err := rewrite(ctx, unit, d.dir, exe, d.budget())
	switch {
	case errors.Is(err, ErrForeign):
		return unit, nil, nil
	case err != nil:
		return unit, nil, err
	case !changed:
		return unit, nil, nil
	}
	now, err := d.unit(ctx)
	if err != nil {
		return unit, nil, err
	}
	return now, []string{"Rewrote " + now.File + " for this icebath."}, nil
}

// Start asks the service manager to start the installed service and waits for it to run the server.
func (d *Daemon) Start(ctx context.Context) (Unit, []string, error) {
	unit, err := d.unit(ctx)
	if err != nil {
		return unit, nil, err
	}
	server, live := d.Server()
	switch {
	case live && !unit.runs(server):
		return unit, nil, refused(ServerUnmanaged, "An icebath server started outside the service already serves this settings folder (process "+
			strconv.Itoa(server.PID)+"). Stop it first, then start the service.")
	case live, unit.State == UnitRunning, unit.State == UnitStarting:
		return unit, []string{capital(unit.Said()) + " is already running."}, nil
	}
	unit, rewrote, err := d.current(ctx, unit)
	if err != nil {
		return unit, nil, err
	}
	os.Remove(filepath.Join(d.dir, stopMark))
	since := time.Now()
	if err := unit.Start(ctx); err != nil {
		return unit, rewrote, err
	}
	unit.State = UnitStarting
	started, lines, err := d.started(ctx, unit, since, "Asked "+unit.Said()+" to start.")
	return started, append(rewrote, lines...), err
}

// startWait bounds how long a started or restarted service gets to run its server before the start counts as unconfirmed. The server
// enters the process registry as soon as it starts, well before it is ready.
const startWait = 30 * time.Second

// started waits until the service runs the server of the folder in a process that started after since, and says so after asked. A
// service that reports its run failed is refused with what it printed; one that runs no server in time is reported, not refused, as a
// slow computer may still start it.
func (d *Daemon) started(ctx context.Context, unit Unit, since time.Time, asked string) (Unit, []string, error) {
	if server, ok := d.back(ctx, unit, since); ok {
		unit.State = UnitRunning
		return unit, []string{asked, capital(unit.Said()) + " runs the icebath server (process " + strconv.Itoa(server.PID) + ")."}, nil
	}
	if now, has, err := UnitOf(ctx, d.dir); err == nil && has && now.State == UnitFailed {
		said := capital(unit.Said()) + " was asked to start, but its run failed. " + now.logs()
		if tail := now.Tail(ctx); tail != "" {
			said = capital(unit.Said()) + " was asked to start, but its run failed. It printed:\n" + tail
		}
		return now, nil, refused(ServiceFailed, said)
	}
	lines := []string{asked, capital(unit.Said()) + " did not run the icebath server within " + strconv.Itoa(int(startWait/time.Second)) +
		" seconds. Check /service status in a moment."}
	if tail := unit.Tail(ctx); tail != "" {
		lines = append(lines, "It printed:\n"+tail)
	}
	return unit, lines, nil
}

// back waits up to startWait for the server of the folder to run under unit in a process that started after since. The process
// registry changes as servers come and go, so the wait follows its folder.
func (d *Daemon) back(ctx context.Context, unit Unit, since time.Time) (Process, bool) {
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	watch := fsx.NewWatch(folder())
	defer watch.Close()
	for {
		for _, process := range OfSettings(Processes(), d.dir) {
			if process.Purpose == Server && unit.runs(process) && !process.Since.Before(since.Add(-time.Second)) {
				return process, true
			}
		}
		// A watch the file system does not report reliably is backed by a look each askPoll.
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(askPoll)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return Process{}, false
		}
	}
}

// supervising returns the service of a server whose service manager discovery found no definition for, such as one written by hand
// with its settings folder in a file icebath cannot read: the server names its own supervisor, so a stop or restart goes through that
// manager, which would otherwise start the server again after it exits. It returns false for a server no service manager runs, and for
// a Task launcher, which the process registry and the restart mark reach.
func supervising(server Process, unit Unit, has bool) (Unit, bool) {
	if server.Supervisor.Kind == "" || server.Supervisor.Kind == Task || has && unit.runs(server) {
		return Unit{}, false
	}
	return Unit{Supervisor: server.Supervisor, Program: server.Program, Folder: server.Settings, State: UnitRunning, loaded: true}, true
}

// later runs act after a short delay, so the answer to the request that asked for it is sent before this process is stopped.
func (d *Daemon) later(act func(ctx context.Context)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), managerWait+ownStopDelay)
		defer cancel()
		if pause(ctx, ownStopDelay) == nil {
			act(ctx)
		}
	}()
}

// Stop stops the server of the settings folder: through its service manager when one supervises it, else by asking the server itself
// to finish and exit.
func (d *Daemon) Stop(ctx context.Context) (Unit, []string, error) {
	unit, has, err := UnitOf(ctx, d.dir)
	if _, refusal := errors.AsType[*Refusal](err); err != nil && !refusal {
		return unit, nil, err
	}
	server, live := d.Server()
	words := "The icebath server was stopped on request."
	switch {
	case !live && has && err == nil && unit.State != UnitStopped:
		if unit.Kind == Task {
			os.Remove(filepath.Join(d.dir, restartMark))
			fsx.Write(filepath.Join(d.dir, stopMark), nil, 0o600)
		}
		return unit, []string{"Asked " + unit.Said() + " to stop."}, unit.Stop(ctx)
	case !live:
		if has && unit.Kind == Task {
			os.Remove(filepath.Join(d.dir, restartMark))
			fsx.Write(filepath.Join(d.dir, stopMark), nil, 0o600)
			if unit.Scope != StartupScope {
				manageStop := unit
				manageStop.State = UnitRunning
				manageStop.Stop(ctx)
			}
		}
		return unit, []string{"No icebath server is running for this settings folder."}, nil
	case server.PID == os.Getpid() && has && unit.runs(server) && unit.Kind != Task:
		d.later(func(ctx context.Context) { unit.Stop(ctx) })
		return unit, []string{capital(unit.Said()) + " is stopping."}, nil
	}
	if other, ok := supervising(server, unit, has); ok {
		if server.PID == os.Getpid() {
			d.later(func(ctx context.Context) { other.Stop(ctx) })
			return other, []string{capital(other.Said()) + " is stopping."}, nil
		}
		return other, []string{"Asked " + other.Said() + " to stop."}, other.Stop(ctx)
	}
	switch {
	case server.PID == os.Getpid():
		presence := d.here()
		if presence == nil {
			return unit, nil, refused(ServiceCommandFailed, "This server is not in the process registry, so it cannot be stopped from here. "+
				"Stop it where it was started.")
		}
		if server.Supervisor.Kind == Task || has && unit.Kind == Task {
			os.Remove(filepath.Join(d.dir, restartMark))
			fsx.Write(filepath.Join(d.dir, stopMark), nil, 0o600)
		}
		d.later(func(context.Context) { presence.End(words) })
		return unit, []string{"This icebath server is stopping."}, nil
	case has && unit.runs(server) && unit.Kind != Task:
		return unit, []string{"Asked " + unit.Said() + " to stop."}, unit.Stop(ctx)
	}
	if err := d.end(ctx, server, Stopping, words, endGrace, goneWait); err != nil {
		return unit, nil, err
	}
	lines := []string{"The icebath server (process " + strconv.Itoa(server.PID) + ") stopped."}
	if has && unit.runs(server) {
		unit.State = UnitStopped
	}
	return unit, lines, nil
}

// Restart stops the server of the settings folder and has its service manager start it again.
func (d *Daemon) Restart(ctx context.Context) (Unit, []string, error) {
	server, live := d.Server()
	found, has, findErr := UnitOf(ctx, d.dir)
	if _, refusal := errors.AsType[*Refusal](findErr); findErr != nil && !refusal {
		return found, nil, findErr
	}
	if other, ok := supervising(server, found, has && findErr == nil); live && ok {
		// The service manager that runs the server restarts it, whichever definition it holds.
		if server.PID == os.Getpid() {
			d.mark()
			d.later(func(ctx context.Context) { other.Restart(ctx) })
			return other, []string{capital(other.Said()) + " is restarting."}, nil
		}
		since := time.Now()
		if err := other.Restart(ctx); err != nil {
			return other, nil, err
		}
		return d.started(ctx, other, since, "Asked "+other.Said()+" to restart.")
	}
	unit, err := d.unit(ctx)
	if err != nil {
		return unit, nil, err
	}
	unit, rewrote, err := d.current(ctx, unit)
	if err != nil {
		return unit, nil, err
	}
	unit, lines, err := d.restart(ctx, unit, server, live)
	return unit, append(rewrote, lines...), err
}

// restart restarts the server of the folder through the installed service unit: it starts a service whose server does not run, has a
// server started by hand stop so the service takes the folder over, leaves the restart mark for a scheduled task's launcher, and asks
// the service manager to restart the server otherwise.
func (d *Daemon) restart(ctx context.Context, unit Unit, server Process, live bool) (Unit, []string, error) {
	words := "The icebath server is restarting on request."
	switch {
	case !live:
		os.Remove(filepath.Join(d.dir, stopMark))
		since := time.Now()
		if err := unit.Restart(ctx); err != nil {
			return unit, nil, err
		}
		unit.State = UnitStarting
		return d.started(ctx, unit, since, "Asked "+unit.Said()+" to start.")
	case !unit.runs(server):
		// The server was started by hand: it is asked to stop, and the service takes the folder over.
		if server.PID == os.Getpid() {
			return unit, nil, refused(ServerUnmanaged, "This server was started outside the service, so nothing would start it again. Stop it "+
				"where it was started, then start the service.")
		}
		if unit.Kind == Task && unit.Scope == StartupScope {
			return unit, nil, refused(ServerUnmanaged, "An icebath server started outside the service serves this settings folder (process "+
				strconv.Itoa(server.PID)+"), and "+unit.Said()+" starts the service only when you sign in. Stop that server, then sign out and "+
				"in again, or keep using it.")
		}
		if err := d.end(ctx, server, Stopping, words, endGrace, goneWait); err != nil {
			return unit, nil, err
		}
		os.Remove(filepath.Join(d.dir, stopMark))
		since := time.Now()
		if err := unit.Start(ctx); err != nil {
			return unit, nil, err
		}
		unit.State = UnitStarting
		return d.started(ctx, unit, since, "The icebath server started by hand stopped. Asked "+unit.Said()+" to start.")
	case unit.Kind == Task:
		// A scheduled task has no restart of its own: the server leaves the restart mark, and the task's launcher starts it again.
		os.Remove(filepath.Join(d.dir, stopMark))
		if err := fsx.Write(filepath.Join(d.dir, restartMark), nil, 0o600); err != nil {
			return unit, nil, refused(ServiceCommandFailed, "The restart mark could not be written: "+err.Error()+".")
		}
		if server.PID != os.Getpid() {
			since := time.Now()
			if err := d.end(ctx, server, Restarting, words, endGrace, goneWait); err != nil {
				os.Remove(filepath.Join(d.dir, restartMark))
				return unit, nil, err
			}
			// If the scheduled task's script host had already exited before the restart mark was written, start the task through Task
			// Scheduler when the server does not return promptly.
			if unit.Scope != StartupScope {
				waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, returned := d.back(waitCtx, unit, since)
				cancel()
				if !returned {
					unit.Start(ctx)
				}
			}
			return d.started(ctx, unit, since, "The icebath server (process "+strconv.Itoa(server.PID)+") stopped for its restart.")
		}
		presence := d.here()
		if presence == nil {
			os.Remove(filepath.Join(d.dir, restartMark))
			return unit, nil, refused(ServiceCommandFailed, "This server is not in the process registry, so it cannot restart itself.")
		}
		d.mark()
		d.later(func(context.Context) { presence.End(words) })
		return unit, []string{capital(unit.Said()) + " is restarting."}, nil
	case server.PID == os.Getpid():
		d.mark()
		d.later(func(ctx context.Context) { unit.Restart(ctx) })
		return unit, []string{capital(unit.Said()) + " is restarting."}, nil
	}
	since := time.Now()
	if err := unit.Restart(ctx); err != nil {
		return unit, nil, err
	}
	unit.State = UnitStarting
	return d.started(ctx, unit, since, "Asked "+unit.Said()+" to restart.")
}

// Remove stops the service, turns it off and deletes the definition icebath wrote.
func (d *Daemon) Remove(ctx context.Context) (Unit, []string, error) {
	unit, has, err := UnitOf(ctx, d.dir)
	if refusal, ok := errors.AsType[*Refusal](err); err != nil && (!ok || refusal.Code == ServiceScopeConflict) {
		return unit, nil, err
	}
	if !has {
		return unit, nil, refused(ServiceAbsent, "No background service is installed for this settings folder.")
	}
	server, live := d.Server()
	own := live && unit.runs(server) && server.PID == os.Getpid()
	if live && unit.runs(server) && unit.Kind == Task && !own {
		if err := d.end(ctx, server, Stopping, "The icebath server was stopped because its service was removed.", endGrace, goneWait); err != nil {
			return unit, nil, err
		}
	}
	lines, err := unit.Remove(ctx)
	if err != nil {
		return unit, lines, err
	}
	if own && unit.Kind == Task {
		if presence := d.here(); presence != nil {
			d.later(func(context.Context) { presence.End("The icebath server stopped because its service was removed.") })
		}
	}
	unit.Enabled, unit.State = false, UnitStopped
	return unit, append(lines, "The background service is removed."), nil
}

// Retire stops the server process pid of the settings folder so that a current server can take the folder over. A server that runs
// under a service manager is restarted through that manager, which starts the installed program. Any other server is asked to finish
// and exit, and ended by force when it stays. It refuses a server of another icebath installation and one it cannot match to a live
// server process of this folder.
func (d *Daemon) Retire(ctx context.Context, pid int) error {
	server, live := d.Server()
	switch {
	case !live || server.PID != pid || pid == os.Getpid() || pid == os.Getppid():
		return refused(OwnerUnverified, "An icebath server of another version serves this settings folder and could not be matched to a "+
			"live icebath server process, so it was left running. Stop it where it was started.")
	case server.Install != ID():
		return refused(OwnerForeign, "The icebath server of another icebath installation ("+server.Program+") serves this settings folder. "+
			"Stop it there, or update that installation.")
	}
	if server.Start != 0 {
		if runs, told := proc.Fares(pid, server.Start); told && !runs {
			return nil
		}
	}
	if server.Supervisor.Kind != "" && server.Supervisor.Kind != Task {
		unit, has, err := UnitOf(ctx, d.dir)
		if has && err == nil && unit.runs(server) {
			return unit.Restart(ctx)
		}
		if other, ok := supervising(server, unit, has && err == nil); ok {
			return other.Restart(ctx)
		}
	}
	if server.Supervisor.Kind == Task {
		os.Remove(filepath.Join(d.dir, stopMark))
		if err := fsx.Write(filepath.Join(d.dir, restartMark), nil, 0o600); err != nil {
			return refused(ServiceCommandFailed, "The restart mark could not be written: "+err.Error()+".")
		}
	}
	return d.end(ctx, server, Restarting, "A newer icebath replaced this server.", retireGrace, retireGone)
}

// end asks the server process to finish its work within grace and exit, waits up to wait for it to go, and ends it by force under its
// start-time guard when it stays.
func (d *Daemon) end(ctx context.Context, server Process, reason Reason, words string, grace, wait time.Duration) error {
	stayed := refused(OwnerStayed, "The icebath server (process "+strconv.Itoa(server.PID)+") did not stop. End that process yourself.")
	markedStop := false
	if reason == Stopping && server.Supervisor.Kind == Task && server.Settings != "" {
		os.Remove(filepath.Join(server.Settings, restartMark))
		if fsx.Write(filepath.Join(server.Settings, stopMark), nil, 0o600) == nil {
			markedStop = true
		}
	}
	clearStop := func() {
		if markedStop && server.Live() {
			os.Remove(filepath.Join(server.Settings, stopMark))
		}
	}
	presence := d.here()
	if presence == nil {
		// Without a registry entry there is no way to ask, so the process gets the signal a service manager would send.
		process, err := os.FindProcess(server.PID)
		if err != nil || process.Signal(syscall.SIGTERM) != nil {
			clearStop()
			return stayed
		}
	} else {
		asked, err := presence.Asking(Ask{Reason: reason, Settings: server.Settings, Want: Spare, Wants: map[int]Want{server.PID: End},
			Until: time.Now().Add(grace), Coming: words})
		if err != nil {
			clearStop()
			return refused(ServiceCommandFailed, err.Error())
		}
		defer asked.Close()
		asked.Wait(ctx)
		if err := asked.Go(words); err != nil {
			clearStop()
			return refused(ServiceCommandFailed, "The icebath server could not be told to stop: "+err.Error()+".")
		}
	}
	if gone(ctx, server, wait) {
		return nil
	}
	if ctx.Err() != nil {
		clearStop()
		return stayed
	}
	// The start time guards against ending an unrelated process that took the number over. A process that no longer runs under its
	// start time is gone.
	runs, told := proc.Fares(server.PID, server.Start)
	switch {
	case told && !runs:
		return nil
	case server.Start == 0 || !told:
		clearStop()
		return stayed
	}
	process, err := os.FindProcess(server.PID)
	if err != nil || process.Kill() != nil {
		clearStop()
		return stayed
	}
	if !gone(ctx, server, killedWait) {
		clearStop()
		return stayed
	}
	return nil
}

// Exited waits up to wait for the process to exit and reports whether it did, on the operating system's exit notification where there is
// one.
func (p Process) Exited(ctx context.Context, wait time.Duration) bool {
	return gone(ctx, p, wait)
}

// Released waits up to wait for the process to exit or to release its registry entry, and reports whether either happened. A program
// that runs an embedded server releases the entry when it stops that server and goes on, so its server is gone while the process lives.
// The entry's files are watched for the release, and looked at each askPoll while the file system does not report their changes
// reliably.
func (p Process) Released(ctx context.Context, wait time.Duration) bool {
	if !p.Live() {
		return true
	}
	bounded, cancel := context.WithTimeout(ctx, wait)
	watch := fsx.NewNameWatch(recordPath(p.key), lockPath(p.key))
	defer watch.Close()
	var looking sync.WaitGroup
	defer looking.Wait()
	defer cancel()
	looking.Go(func() {
		for {
			var timer *time.Timer
			var tick <-chan time.Time
			if !watch.Trusted() {
				timer = time.NewTimer(askPoll)
				tick = timer.C
			}
			select {
			case <-bounded.Done():
			case <-watch.Changed():
			case <-tick:
			}
			if timer != nil {
				timer.Stop()
			}
			if bounded.Err() != nil {
				return
			}
			if !p.Live() {
				cancel()
				return
			}
		}
	})
	return awaitExit(bounded, p.PID) || !p.Live()
}

// gone waits up to wait for the server process to exit, and reports whether it did. A process whose registry entry is released has
// exited, so the entry is looked at before and after the wait is set up, which also covers a process number taken over meanwhile.
func gone(ctx context.Context, server Process, wait time.Duration) bool {
	if !server.Live() {
		return true
	}
	bounded, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return awaitExit(bounded, server.PID) || !server.Live()
}
