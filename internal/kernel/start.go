package kernel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// errServiceStop is the stop cause when the Windows service manager asks icebath to stop.
var errServiceStop = errors.New("the Windows service manager asked icebath to stop")

// errProgramStop is the stop cause when icebath ends its own run context.
var errProgramStop = errors.New("icebath stopped itself")

// ErrRunning refuses a second icebath server in a process that runs one already.
var ErrRunning = errors.New("An icebath server already runs in this process. Stop it before starting another one.")

// occupied is set while an icebath server runs in this process, from the moment Main or Embed takes it until that server fully stopped.
// Every icebath package logs through one process-wide logger, which routes the records of one settings folder, and a server keeps more
// that is one per process (the record its children are stamped with, the IPv4 preference, the fence lifetime), so one server runs at a
// time.
var occupied atomic.Bool

// Main runs the icebath server for the life of the process. It stops the server on a termination signal, writes what ended a failed
// run to standard error, and ends the process with the status the run asked for.
func Main() {
	// The orphan reaper of a Linux server works on the initial OS thread, which the main function of a program starts on. Holding it
	// first keeps this goroutine there through the steps below, until the reaper takes it.
	defer proc.Hold()()
	// The credential a terminal pane hands the program it runs leaves the environment before anything starts a process. An embedded
	// server leaves its program's environment alone, and keeps the credential from what it starts through terminal.ChildEnv instead.
	terminal.DropPaneToken()
	// The program file is identified first, before a Windows service starts, while it is still the file this process runs.
	skills.Pin()
	// Name lookups go to the DNS servers the platform lists before anything connects.
	httpx.ConfigureResolver()
	proc.Main(func() {
		signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			signals = append(signals, syscall.SIGHUP)
		}
		signaled, stop := signal.NotifyContext(context.Background(), signals...)
		defer stop()
		ctx, end := context.WithCancelCause(signaled)
		defer end(nil)
		// Forward a Windows service stop request to the stop context, naming it as the cause the shutdown forensics record.
		go func() {
			select {
			case <-proc.Stopping():
				end(errServiceStop)
			case <-ctx.Done():
			}
		}()
		stopAfter := context.AfterFunc(ctx, func() {
			stop()
			secondSignal(signals)
		})
		err := run(ctx)
		stopAfter()
		if err != nil {
			code := 1
			if status, ok := errors.AsType[interface {
				error
				ExitCode() int
			}](err); ok {
				code = status.ExitCode()
			}
			for _, line := range FormatErrors(err) {
				fmt.Fprintln(os.Stderr, line)
			}
			proc.Exit(code)
		}
	})
}

// secondSignal ends the process at once on a second termination signal, after the queued log records are written.
func secondSignal(signals []os.Signal) {
	second := make(chan os.Signal, 1)
	signal.Notify(second, signals...)
	go func() {
		got := <-second
		logs.Spill()
		signal.Reset(signals...)
		if self, err := os.FindProcess(os.Getpid()); err == nil && self.Signal(got) == nil {
			time.Sleep(time.Second)
		}
		proc.Exit(1)
	}()
}

// run finds the settings folder and the profile this server starts on, composes the server and serves until ctx ends.
func run(ctx context.Context) error {
	if !occupied.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer occupied.Store(false)
	// The file watch self-test works in a folder in the temporary folder, which it removes before this process ends.
	defer fsx.EndWatchProof()
	// The startup watchdog has the service manager start a stalled server again.
	startup := launch.NewStartup()
	defer startup.Disarm()
	startup.Arm(0)
	boot, err := profile.Booted(true)
	if err != nil {
		return err
	}
	dir, pinned, err := profile.Home()
	if err != nil {
		return err
	}
	picked, by := profile.Chosen(pinned)
	name := picked
	if name == "" {
		name = profile.Opening(dir)
	}
	if name != "" {
		if sudo := profile.SudoHome(dir, name); sudo != "" {
			dir, picked = sudo, name
		}
	}
	startup.Logs(filepath.Join(dir, "logs"))

	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	ctx = launch.WithStartup(ctx, startup)
	cfg := config.New(dir)
	// The server password a launch gives leaves this process's environment before the server starts any process, so no process it starts
	// inherits it, and the settings keep it for the run. An embedded server leaves its program's environment alone, and the environments
	// it builds for what it starts leave the variable out instead.
	cfg.Take(serverconfig.TokenVariable)
	prog := Compose(ctx, func() { end(errProgramStop) }, cfg)
	return prog.Start(Options{Dir: dir, Boot: boot, Picked: picked, PickedBy: by})
}

// Start serves icebath as the standalone server of the process until the program's context ends, then releases every host in shutdown
// order.
func (p *Program) Start(opts Options) (err error) {
	ctx := p.ctx
	// The gateway counts this process's stop in the notice loop chain, also when the start fails before the server registers.
	p.gw.Serves()
	// Ask systemd for more start time from before this server's profile loads until it serves, stops or closes.
	p.Server.Boot(ctx)
	// The server judges each process that reaches it by whether this process started it, so every process started from here on joins
	// this process's enclosure.
	server.Enclose()

	kill := func() {
		p.tm.KillForeground(true)
		p.lg.Spill()
	}
	// Flush queued log records before the startup watchdog exits on a stalled start.
	launch.StartupOf(ctx).Flushing(p.lg.Spill)
	status := func() int {
		if code := int(p.exitCode.Load()); code != 0 {
			return code
		}
		// A watchdog exit means teardown failed, even when the original stop was clean.
		return 1
	}
	stopSignaled := p.ln.Signaled(ctx, kill, status)
	defer stopSignaled()
	watch := &stopWatch{di: p.di, kill: kill}
	// The launch exit timers never fire before the shutdown watchdog has finished its dump and exit record.
	p.ln.Backstopped(p.di.Backstop)
	// The shutdown watchdog ends a wedged stop with the status the stop was for.
	p.di.Exits(status)
	// Record who asked the server to stop and arm the shutdown watchdog the moment the stop context ends.
	stopWatchAfter := context.AfterFunc(ctx, func() { watch.arm(context.Cause(ctx)) })

	var here *install.Presence
	stacks, unnamed := func() {}, func() {}
	defer func() {
		stopWatchAfter()
		// Disarm the startup watchdog before cleanup so the exit watchdogs govern shutdown.
		launch.StartupOf(ctx).Disarm()
		// A server that returned on its own, such as after a listen error, still stops under the shutdown watchdog.
		watch.arm(exitCause(err))
		stopCleaning := p.ln.Cleaning(kill, status)
		defer stopCleaning()
		unnamed()
		// Stores, config and logs close first, then the process record, and the presence entry closes last.
		stopped, unrecorded := p.Stop(), p.self.Close()
		if left := errors.Join(stopped, here.Close(), unrecorded); left != nil {
			err = errors.Join(err, left)
		}
		// Teardown finished: the shutdown watchdog stands down and SIGUSR2 no longer dumps stacks.
		watch.stand()
		stacks()
	}()

	if err := p.Server.Become(p.pr.Hand(ctx, opts.Boot)); err != nil {
		return err
	}
	if opts.Boot.Marked {
		p.Config.Seed(opts.Boot.Defaults, profile.Default)
	}
	p.hear()
	if err := p.record(opts.Dir, running.AsServer, opts.Picked); err != nil {
		return err
	}
	// Record startup watchdog exits and memory pressure before terminating stalled starts.
	launch.StartupOf(ctx).Recording(p.di.Exiting)

	// The IPv4 preference applies before this process makes its first outbound connection, which loading a profile from remote settings
	// can make.
	p.nw.Start()
	if err := p.pr.Load(ctx, opts.Picked, opts.PickedBy, os.Stderr); err != nil {
		return err
	}
	// The startup watchdog settings apply once the settings loaded, and environment variables take precedence over them.
	launch.StartupOf(ctx).Configure(p.Config)

	p.lg.Open()
	stacks = dumpOnSignal(p.lg.Folder())
	p.di.Start()
	p.mo.As(install.Server)
	proc.Retitle(proc.Title{Server: true, Profile: p.Config.Profile()})

	here, unnamed = p.present(install.Announce{Purpose: install.Server, Settings: opts.Dir})
	p.fr.Follow(ctx)
	// The server's logs are kept and its stop budget known before its restart-loop backoff, so both hold while it waits there.
	p.pr.Runtime()
	p.pr.Activate(ctx)
	// The tasks an install leaves to the server run once the profile is loaded.
	p.sh.Start()
	p.Server.Limit()
	p.di.Activate()
	p.lg.Upkeep()
	// The terminal host prunes the scratch folder of every profile while the server runs.
	p.tm.Upkeep()
	p.nw.Follow()
	p.up.Attend(here)
	p.fr.Unattended(ctx)
	// End a server that stops answering its own liveness probe, so its service manager starts a fresh one.
	p.di.Guarding(p.answers(), kill)
	// The restart-loop backoff waits before serving, and the startup watchdog counts that wait as progress.
	p.ln.Storm(ctx)
	return p.serve(ctx, here)
}

// clients reports how many clients are attached to the server and when one was last active, for the idle watcher: windows with an open
// stream, editor connections, the HTTP API's turns, streams and waits, and the clients other plain HTTP routes keep attached, such as the
// MCP endpoint's sessions and the agent desktop's viewers (server.Attendant).
func (p *Program) clients() (int, time.Time) {
	total, last := p.Server.Windows.Attached()
	for _, attached := range []func() (int, time.Time){p.eh.Attached, p.ah.Attached, p.Server.Attended} {
		n, at := attached()
		total += n
		if at.After(last) {
			last = at
		}
	}
	return total, last
}

// serve starts every service of the standalone server and answers clients until ctx ends.
func (p *Program) serve(ctx context.Context, here *install.Presence) error {
	log.Info().Str("profile", p.Config.Profile()).Str("settings", p.Config.Dir()).Msg("Starting the icebath server")
	p.Server.Adopt()
	p.sc.Serve(p.Server.Notices)
	// The server tells its own notices, so the offer to import another agent's setup appears there.
	p.mg.Start(ctx)
	p.rn.Schedules(!p.sessionsOnly())
	// Settle termination signals with the service manager before chat apps hear about the stop, so planned restarts announce as restarts.
	p.rn.Deciding(func() {
		p.stopOrdered(ctx, here)
	})
	// Suspend this machine, or end a server started by hand, once nothing happens for the time the lifecycle settings give.
	p.gw.Sleeping(gateway.Sleep{
		Busy:      p.awake,
		Clients:   p.clients,
		Attaching: p.Server.Attaching,
		Goodbye:   p.reporter,
		End:       p.idleEnd(here),
	})
	p.open(ctx, true)
	err := p.Server.Serve(ctx)
	if errors.Is(err, server.ErrControlConflict) && ctx.Err() == nil {
		err = p.retire(ctx, err)
	}
	// A server its service manager started while another server holds the settings folder ends with the status every service
	// definition leaves stopped: started again it would only find the folder held again, every few seconds, for good.
	if errors.Is(err, server.ErrControlConflict) && install.Supervised().Kind != "" {
		p.exitCode.Store(install.HeldExit)
		log.Error().Str("settings", p.Config.Dir()).Str("supervisor", install.Supervised().Said()).
			Msg("Another icebath server already serves this settings folder, so this server stops and is not started again")
		return errors.Join(err, heldExit{})
	}
	// The runner settled the stop already when it began to wind down, and this covers a stop the runner had not reached yet.
	p.stopOrdered(ctx, here)
	// A planned restart through the restart policy of a systemd unit or container ends the process with its status.
	if code := p.exitCode.Load(); code != 0 {
		return errors.Join(err, exitStatus(code))
	}
	return err
}

// retire answers a conflict over the settings folder that a server an older icebath left running causes: that server is retired once,
// through its service manager or by asking it to finish, within client.RetireBudget, as a client that finds it does, and this server
// serves in its place. Any other holder keeps the folder, and conflict is returned: a newer server, a program that hosts the folder
// with its embedded server, and any server while an update of this installation is in progress.
func (p *Program) retire(ctx context.Context, conflict error) error {
	seen := client.Observe(ctx, p.Config.Dir())
	if !seen.Older() || seen.Identity.Embedded || seen.UpdatePaused {
		return conflict
	}
	retiring, done := context.WithTimeout(ctx, client.RetireBudget)
	err := p.daemon.Retire(retiring, seen.Identity.PID)
	done()
	if err != nil {
		log.Warn().Err(err).Int("server", seen.Identity.PID).Msg("The server an older icebath left on this settings folder was not retired")
		return errors.Join(conflict, err)
	}
	log.Info().Int("server", seen.Identity.PID).Msg("Retired the server an older icebath left on this settings folder")
	return p.Server.Serve(ctx)
}

// hear routes the warnings the settings, the profiles and the logs raise to tell, before any of them loads.
func (p *Program) hear() {
	p.Config.Telling(func(text string) { p.tell("", text) })
	p.pr.Telling(p.tell)
	p.lg.Telling(func(text string) { p.tell("", text) })
}

// record registers this process in the process records of the settings folder dir as purpose, starting on the profile picked, and
// hands the record to the hosts that keep their state in it.
func (p *Program) record(dir, purpose, picked string) error {
	record, err := running.Join(dir, running.Process{
		Key: running.NewKey(), Purpose: purpose, Install: install.ID(),
		Program: install.Program(), Version: install.Running().Version,
		Start: picked, Spawner: terminal.SpawnedBy(),
	})
	if err != nil {
		return fmt.Errorf("icebath could not record this server in the settings folder %s: %w. Check that the folder is writable.", dir, err)
	}
	p.self = record
	p.pr.Running(p.self)
	p.tm.Running(p.self)
	p.s.Running(p.self)
	// Report host memory pressure and memory-triggered exits to the process record.
	p.di.Running(p.self)
	return nil
}

// present announces this process in the registry of the icebath processes of this account as announce says (its purpose, settings
// folder, supervisor and whether a program's embedded server is dedicated), so updates, uninstalls and the other servers of the folder
// reach it. A zero supervisor lets the registry name the service manager that runs this process. The entry names the active profile
// from then on, since updates and uninstalls name the process by it, until unnamed runs.
func (p *Program) present(announce install.Announce) (here *install.Presence, unnamed func()) {
	announce.Key, announce.Profile, announce.Started = p.self.Key(), p.Config.Profile(), terminal.StartTime
	here, unseen := install.Present(announce, func() string {
		// Another process asks through this entry what a stop would cut off, and an update waits on it: both count the work in
		// progress and the work that starts a turn later, such as a background delegation, as a restart asked for here does.
		if why := p.pr.Busy(); why != "" {
			return why
		}
		return p.pr.Awaited()
	}, p.end)
	if unseen != nil {
		p.tell("", unseen.Error())
	}
	p.others.Presence(here)
	// The daemon asks another server of this settings folder to stop through this process's registry entry.
	p.daemon.Present(here)
	name := func() {
		if err := here.SetProfile(p.Config.Profile()); err != nil {
			log.Debug().Err(err).Msg("Failed to record the active profile in the process registry")
		}
	}
	// The windows a profile records and every change of the active profile both name the profile the entry gives.
	p.pr.OnRecord(func([]running.Window) { name() })
	return here, p.Config.Follow(name)
}

// sessionsOnly reads whether the settings make this a sessions-only server and tells the chat apps. A sessions-only server claims no
// schedules, so it connects no chat apps and fires no scheduled jobs, while Run now still runs a job.
func (p *Program) sessionsOnly() bool {
	only := p.Config.GetBool(gatewayconfig.SessionsOnly)
	p.gw.SessionsOnly(only)
	return only
}

// open starts the sessions this server serves and the work around them: background commands that outlive their run, approvals, the
// runner, the session stores, the models check, and with here voice mode on this computer's microphone and speakers as the settings ask.
// The server that serves the settings folder passes here, a private server, which keeps to the clients of its program, does not. The
// sessions this process owns count as its work from here on.
func (p *Program) open(ctx context.Context, here bool) {
	p.tm.Outlive()
	p.ap.Serve()
	p.rn.Serve()
	p.s.Start(ctx)
	// The models host tells this server's clients, once, which configured models their provider no longer serves.
	p.m.Start()
	if here {
		// Voice mode on this computer starts for the profile whose voice.here.enabled is on, and follows the settings from here on.
		p.vo.Serve(ctx)
	}
	p.storing.Store(true)
	p.pr.Worked()
}

// tell keeps a startup or runtime warning as a server notice for profile and logs it. An embedded server also tells the program that runs
// it.
func (p *Program) tell(profile, text string) {
	told(p.Server.Notices, p.lg.Masked, profile, text)
	if p.events != nil {
		p.events.notice(profile, p.lg.Masked(profile, strings.TrimSpace(text)))
	}
}

// told keeps a warning as a notice for profile, masked by mask as log lines are, and logs it.
func told(notices *server.Notices, mask func(profile, text string) string, profile, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	notices.Tell(profile, mask(profile, text))
	log.Warn().Str("profile", profile).Msg(text)
}

// answers returns the liveness watchdog's probe: whether this process serves its address now and, when it does, whether its own
// liveness endpoint answered before the check's context ended. A server that is not listening yet, or any more, is not serving.
func (p *Program) answers() diagnostics.Answers {
	probe := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context) (serving, answered bool) {
		at, _ := p.Server.Serving()
		if at == "" {
			return false, false
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodHead, loopback(at)+server.LivePath, nil)
		if err != nil {
			return true, false
		}
		response, err := probe.Do(request)
		if err != nil {
			return true, false
		}
		response.Body.Close()
		return true, response.StatusCode == http.StatusOK
	}
}

// loopback returns the URL this process reaches its own server at, using the loopback address for an unspecified listening host.
func loopback(listening string) string {
	host, port, err := net.SplitHostPort(listening)
	if err != nil {
		return "http://" + listening
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return "http://" + net.JoinHostPort(host, port)
}
