package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverserver "github.com/nickheyer/icebath/v2/internal/server/server"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	serverRecheck = 30 * time.Second
	serverAsk     = 5 * time.Second
	letGoWait     = 5 * time.Second
	letGoPoll     = 100 * time.Millisecond
)

// errServerArgs rejects extra arguments passed to icebath server.
var errServerArgs = errors.New("icebath server does not accept arguments.\nUsage: icebath server")

// Start runs icebath as a server, frontend window, or CLI command based on opts and releases resources on exit.
func (p *Program) Start(opts RunOptions, front Frontend) (err error) {
	ctx := p.ctx
	if opts.Serving {
		// The gateway counts this process's stop in the notice loop chain, also when the start fails before the server registers.
		p.gw.Serves()
	}
	if opts.Serving && len(opts.Args) > 1 {
		launch.StartupOf(ctx).Disarm()
		return errors.Join(errServerArgs, p.Stop())
	}
	args, dir, serving, boot, picked, by := opts.Args, opts.Dir, opts.Serving, opts.Boot, opts.Picked, opts.PickedBy
	if serving {
		// Ask systemd for more start time from before this server's profile loads until it serves, stops or closes.
		p.Server.Boot(ctx)
	}
	p.front = front
	if attacher, ok := front.(Attacher); ok {
		// Attach registers frontend-owned host facets onto the composed program before startup proceeds.
		attacher.Attach(p)
	}
	if drawer, ok := front.(MarkdownDrawer); ok {
		if md := drawer.Markdown(); md != nil {
			// Draw gives the CLI the frontend's themed markdown renderer for command output.
			p.c.Draw(md)
		}
	}
	if picker, ok := front.(SessionPicker); ok {
		if pk := picker.Picker(); pk != nil {
			// Picking gives sessions browse the frontend's interactive session picker.
			p.ssc.Picking(pk)
		}
	}
	// A server, and a window that may host its settings folder, judge each process that reaches them by whether this process started it,
	// so every process started from here on joins this process's enclosure. A command that does not open a window judges nothing, so it
	// never needs the enclosure.
	if serving || front != nil && p.opens(args) {
		server.Enclose()
	}
	// A frontend has attached its own facets since the program was composed, so the threat scanner reads the declared variables again.
	p.pm.Naming(func() []string { return prompt.DeclaredEnv(p.Config) })

	kill := func() {
		p.tm.KillForeground(true)
		p.lg.Spill()
	}
	// Flush queued log records before the startup watchdog exits on a stalled start.
	launch.StartupOf(ctx).Flushing(p.lg.Spill)
	exitStatusFn := func() int {
		if code := int(p.exitCode.Load()); code != 0 {
			return code
		}
		// A watchdog exit means teardown failed, even when the original stop was clean.
		return 1
	}
	stopSignaled := p.ln.Signaled(ctx, kill, exitStatusFn)
	defer stopSignaled()
	completing := cli.Completing(args)
	watch := &stopWatch{di: p.di, kill: kill}
	stopWatchAfter := func() bool { return false }
	if serving {
		p.lg.Serves()
		// The launch exit timers never fire before the shutdown watchdog has finished its dump and exit record.
		p.ln.Backstopped(p.di.Backstop)
		// The shutdown watchdog ends a wedged stop with the status the stop was for.
		p.di.Exits(exitStatusFn)
		// Record who asked the server to stop and arm the shutdown watchdog the moment the stop context ends.
		stopWatchAfter = context.AfterFunc(ctx, func() { watch.arm(context.Cause(ctx)) })
	}

	var here *install.Presence
	var recheck context.CancelFunc
	stacks := func() {}
	defer func() {
		stopWatchAfter()
		// Disarm the startup watchdog before cleanup so the exit watchdogs govern shutdown.
		launch.StartupOf(ctx).Disarm()
		if serving {
			// A server that returned on its own, such as after a listen error, still stops under the shutdown watchdog.
			watch.arm(exitCause(err))
		}
		if recheck != nil {
			recheck()
		}
		stopCleaning := p.ln.Cleaning(kill, exitStatusFn)
		defer stopCleaning()
		// Drain attached terminals and stop the shared-session listener while stores, config and logs are open, then close the control
		// channel after sessions and the process record close, and close the presence entry last.
		release := p.unhost()
		stopped, unrecorded := p.Stop(), p.self.Close()
		release()
		if left := errors.Join(stopped, here.Close(), unrecorded); left != nil {
			err = errors.Join(err, left)
		}
		// Teardown finished: the shutdown watchdog stands down and SIGUSR2 no longer dumps stacks.
		watch.stand()
		stacks()
	}()

	if err := p.Server.Become(p.pr.Hand(ctx, boot)); err != nil {
		return err
	}
	if boot.Marked {
		p.Config.Seed(boot.Defaults, profile.Default)
	}

	router := &WarningRouter{serving: serving, notices: p.Server.Notices, mask: p.lg.Masked}
	p.router = router
	p.Config.Telling(func(text string) { router.Tell("", text) })
	p.pr.Telling(router.Tell)
	if !completing {
		p.lg.Telling(func(text string) { router.Tell("", text) })
	}

	if !completing {
		purpose := running.AsCommand
		if serving {
			purpose = running.AsServer
		}
		record, err := running.Join(dir, running.Process{
			Key: running.NewKey(), Purpose: purpose, Install: install.ID(),
			Program: install.Program(), Version: install.Running().Version,
			Start: picked, Spawner: terminal.SpawnedBy(),
		})
		if err != nil {
			return fmt.Errorf("failed to register process in %s: %w", dir, err)
		}
		p.self = record
		p.pr.Running(p.self)
		p.tm.Running(p.self)
		p.s.Running(p.self)
		// Report host memory pressure and memory-triggered exits to the process record.
		p.di.Running(p.self)
		// Record startup watchdog exits and memory pressure before terminating stalled starts.
		launch.StartupOf(ctx).Recording(p.di.Exiting)
	}

	// The IPv4 preference applies before this process makes its first outbound connection, which loading a profile from remote settings
	// can make. Following later changes to it starts with the first wait on a remote server or with activation.
	p.nw.Start()
	load := p.pr.Load
	if completing {
		// Shell completion needs only the profile and its language, so it reads them without writing or starting anything.
		load = p.pr.Peek
	}
	if err := load(ctx, picked, by, os.Stderr); err != nil {
		return err
	}
	if serving {
		// Apply startup watchdog settings after loading config; environment variables take precedence.
		launch.StartupOf(ctx).Configure(p.Config)
	}

	defer p.console()()
	p.st.Waiting(func() time.Duration { return p.Config.GetDuration(appconfig.StartupWait) })
	p.lg.Open()
	if !completing {
		stacks = dumpOnSignal(p.lg.Folder())
	}
	p.di.Start()

	purpose := install.Window
	if serving {
		purpose = install.Server
	}
	p.mo.As(purpose)
	// A server takes its title here, and a window or command takes its title when it joins its profile.
	if serving {
		proc.Retitle(proc.Title{Server: true, Profile: p.Config.Profile()})
	}

	if !completing {
		var unseen error
		here, unseen = install.Present(install.Announce{
			Key: p.self.Key(), Purpose: purpose, Settings: dir,
			Profile: p.Config.Profile(), Started: terminal.StartTime,
		}, func() string {
			// Another process asks through this entry what a stop would cut off, and an update waits on it: both count the work in
			// progress and the work that starts a turn later, such as a background delegation, as a restart asked for here does.
			if why := p.pr.Busy(); why != "" {
				return why
			}
			return p.pr.Awaited()
		}, p.end)
		if unseen != nil {
			router.Tell("", unseen.Error())
		}
		if !serving {
			p.pr.OnRecord(func(windows []running.Window) {
				if len(windows) > 0 {
					here.SetProfile(windows[0].Profile)
				}
			})
		}
		p.others.Presence(here)
		// The daemon asks another server of this settings folder to stop through this process's registry entry.
		p.daemon.Present(here)
	}
	// Work this process needs only once it serves, opens a window or runs a command that does work waits for that moment, so help, shell
	// completion and a refused command never do it.
	p.activate = sync.OnceFunc(func() {
		p.pr.Runtime()
		p.pr.Activate(ctx)
		p.Server.Limit()
		p.di.Activate()
		p.lg.Upkeep()
		p.nw.Follow()
		if here != nil {
			p.up.Attend(here)
		}
	})

	serve := func(ctx context.Context) error {
		log.Info().Str("profile", p.Config.Profile()).Str("settings", p.Config.Dir()).Msg("Starting the icebath server")
		p.Server.Adopt()
		if err := p.self.Update(func(procRec *running.Process) { procRec.Purpose = running.AsServer }); err != nil {
			log.Warn().Err(err).Msg("Failed to update process purpose to server")
		}
		p.sc.Serve(p.Server.Notices)
		// The server tells its own notices, so the offer to import another agent's setup appears there.
		p.mg.Start(ctx)
		// A sessions-only server claims no schedules, so it connects no chat apps and fires no scheduled jobs; Run now still runs a job.
		sessionsOnly := p.Config.GetBool(gatewayconfig.SessionsOnly)
		p.gw.SessionsOnly(sessionsOnly)
		p.rn.Schedules(!sessionsOnly)
		// Settle termination signals with the service manager before chat apps hear about the stop, so planned restarts announce as restarts.
		p.rn.Deciding(func() {
			p.stopOrdered(ctx, here)
		})
		// Suspend this machine, or end a server started by hand, once nothing happens for the time the lifecycle settings give. Only
		// this long-lived server arms it: a window's built-in server lives as long as its window.
		p.gw.Sleeping(gateway.Sleep{
			Busy: p.awake,
			Clients: func() (int, time.Time) {
				total, last := p.Server.Windows.Attached()
				if n, at := p.eh.Attached(); n > 0 || at.After(last) {
					total += n
					if at.After(last) {
						last = at
					}
				}
				if n, at := p.ah.Attached(); n > 0 || at.After(last) {
					total += n
					if at.After(last) {
						last = at
					}
				}
				return total, last
			},
			Attaching: p.Server.Attaching,
			Goodbye:   p.reporter,
			End:       p.idleEnd(here),
		})
		p.tm.Outlive()
		p.ap.Serve()
		p.rn.Serve()
		p.s.Start(ctx)
		// The models host tells this server's windows, once, which configured models their provider no longer serves.
		p.m.Start()
		p.storing.Store(true)
		p.pr.Worked()
		err := p.Server.Serve(ctx)
		// A server its service manager started while another server holds the settings folder ends with the status every service
		// definition leaves stopped: started again it would only find the folder held again, every few seconds, for good.
		if errors.Is(err, server.ErrControlConflict) && install.Supervised().Kind != "" {
			p.exitCode.Store(install.HeldExit)
			log.Error().Str("settings", p.Config.Dir()).Str("supervisor", install.Supervised().Said()).
				Msg("Another icebath server already serves this settings folder, so this server stops and is not started again")
			return errors.Join(err, heldExit{})
		}
		// Settled already when the runner began to wind down; this covers a stop the runner had not reached yet.
		p.stopOrdered(ctx, here)
		// A planned restart through the restart policy of a systemd unit or container ends the process with its status.
		if code := p.exitCode.Load(); code != 0 {
			return errors.Join(err, exitStatus(code))
		}
		return err
	}

	if serving {
		// A server activates before its restart-loop backoff, so its logs are kept and its stop budget known while it waits there.
		p.activate()
		defer sessionscli.Told(context.WithoutCancel(ctx), client.InProcess(p.Server.Services, nil), os.Stderr)
		p.fr.Unattended(ctx)
		// End a server that stops answering its own liveness probe, so its service manager starts a fresh one.
		p.di.Guarding(p.answers(), kill)
		// Apply restart-loop backoff before serving; the startup watchdog counts this wait as progress.
		p.ln.Storm(ctx)
		return serve(ctx)
	}

	return p.runWindowOrCommand(ctx, args, by, opts.Yolo, opts.ResumeToken, here, router, &recheck)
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
		request, err := http.NewRequestWithContext(ctx, http.MethodHead, localAddress(at)+server.LivePath, nil)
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

// getenv reads an environment variable from the active profile on this machine, or from the local host when connected to a server on
// another machine.
func (p *Program) getenv(profileName, name string) string {
	if p.remote() {
		return p.Config.Computer(name)
	}
	return p.Config.EnvOf(cmp.Or(profileName, p.window.Profile()), name)
}

// used reads the active setting value for the window profile as YAML, returning "null" when unset.
func used(ctx context.Context, settings configv1connect.ConfigServiceClient, key string) (string, error) {
	response, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Raw: true})
	if err != nil {
		return "", fmt.Errorf("failed to read setting %s: %w", key, err)
	}
	if !response.GetFound() {
		return "null", nil
	}
	return response.GetJson(), nil
}

func (p *Program) runWindowOrCommand(
	ctx context.Context,
	args []string,
	pickedBy string,
	yolo bool,
	resumeToken string,
	here *install.Presence,
	router *WarningRouter,
	recheck *context.CancelFunc,
) error {
	cfg := p.Config
	// No window can claim a profile until it has selected a host.
	p.rn.Schedules(false)
	window := client.NewWindow(cfg.Profile())
	window.Yolo(yolo)
	window.Pings(serverserver.Ping)
	// Apply request wait timeouts even in headless command mode.
	window.Waits(func() time.Duration { return cfg.GetDuration(appconfig.RequestWait) }, nil)
	p.window = window

	var spoken *lang.Language
	speak := func(ctx context.Context, conn *connect.Client) {
		local := cfg
		if !p.remote() && cfg.Exists(window.Profile()) {
			local = cfg.In(window.Profile())
		}
		var named string
		if value, err := used(ctx, configv1connect.NewConfigServiceClient(conn), languagesconfig.Use); err == nil {
			json.Unmarshal([]byte(value), &named)
		}
		id, ok := p.lh.Resolve(local, named)
		if !ok {
			id, ok = p.lh.Resolve(local, languages.Computer())
		}
		if !ok {
			id = "en"
		}
		spoken = p.lh.Language(local, id)
		window.Speak(spoken.ID())
		if speaker, ok := p.front.(Speaker); ok {
			speaker.Speak(spoken)
		}
	}

	letGo := func(ctx context.Context) bool {
		own := agentv1connect.NewAgentServiceClient(client.InProcess(p.Server.Services, window))
		deadline := time.Now().Add(letGoWait)
		for {
			stream, err := own.Ongoing(ctx, &agentv1.OngoingRequest{})
			if err != nil {
				return true
			}
			listed, err := stream.Receive()
			stream.Close()
			if err != nil {
				return true
			}
			watched := false
			for _, s := range listed.GetSessions() {
				_, err := own.Shut(ctx, &agentv1.ShutRequest{SessionId: s.GetSessionId(), Profile: s.GetProfile(), Idle: true})
				switch connect.CodeOf(err) {
				case connect.CodeFailedPrecondition:
					watched = true
				case connect.CodeAborted:
					return false
				}
			}
			if !watched || time.Now().After(deadline) {
				return true
			}
			select {
			case <-ctx.Done():
				return true
			case <-time.After(letGoPoll):
			}
		}
	}

	underWay := func(ctx context.Context, then string) string {
		own := agentv1connect.NewAgentServiceClient(client.InProcess(p.Server.Services, window))
		working, waiting, subagents := 0, 0, 0
		if stream, err := own.Ongoing(ctx, &agentv1.OngoingRequest{}); err == nil {
			listed, err := stream.Receive()
			stream.Close()
			if err == nil {
				for _, s := range listed.GetSessions() {
					switch {
					case s.GetWaiting():
						waiting++
					case s.GetBusy() && s.GetRelation() == "subagent":
						subagents++
					case s.GetBusy():
						working++
					}
				}
			}
		}
		verb := func(n int) string {
			if n == 1 {
				return " is "
			}
			return " are "
		}
		var parts []string
		if working > 0 {
			parts = append(parts, strs.Count(working, "session")+verb(working)+"working")
		}
		if waiting > 0 {
			parts = append(parts, strs.Count(waiting, "session")+verb(waiting)+"waiting for you")
		}
		if subagents > 0 {
			parts = append(parts, strs.Count(subagents, "subagent")+verb(subagents)+"running")
		}
		switch {
		case len(parts) > 0:
			return strs.And(parts) + " on the local server. Stop them or wait for completion, then " + then + "."
		case p.pr.Busy() != "":
			return "The local server is busy. Wait for it to finish, then " + then + "."
		}
		return ""
	}

	var consent func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision
	if consenter, ok := p.front.(Consenter); ok {
		consent = consenter.Consent
	}
	// This computer is offered only to a server on another machine, and only as the user chose on this computer.
	p.computer = newComputer(cfg.Dir(), cmp.Or(install.Running().Version, "unknown"), func() string {
		// The driver this computer's programs installed counts as well as one on PATH.
		if p.pk == nil {
			return ""
		}
		if installed, err := p.pk.Installed(client.DeviceDriver, false); err == nil && installed != nil {
			return installed.Binary
		}
		return ""
	}, consent)
	seat := &Terminal{
		window:      window,
		state:       p.st,
		local:       client.InProcess(p.Server.Services, nil),
		dir:         cfg.Dir(),
		resumeToken: resumeToken,
		profileDir: func(name string) string {
			return cfg.ProfileDir(cmp.Or(name, window.Profile(), p.st.Profile(), cfg.Profile()))
		},
		defaultProfile: cfg.Profile,
		requestWait:    func() time.Duration { return cfg.GetDuration(appconfig.RequestWait) },
		shellEnv: func(profileName string) []string {
			if !p.remote() {
				return proc.Environ(cfg.In(cmp.Or(profileName, window.Profile(), cfg.Profile())).Carried())
			}
			carried := cfg.In(cmp.Or(p.st.Profile(), cfg.Profile())).Carried()
			if active := cmp.Or(profileName, window.Profile()); active != "" {
				carried[config.WindowVariable] = active
			}
			return proc.Environ(carried)
		},
		computer: p.computer,
		getenv:   p.getenv,
		refuses: func(profileName, backend, then string) string {
			if p.st.Running() != "" {
				return ""
			}
			if backend == "" {
				if saved, err := p.st.Backend(profileName); err == nil {
					backend = saved
				}
			}
			if backend == "" {
				return ""
			}
			why := underWay(ctx, then)
			if why == "" || p.st.Reach(ctx, profileName, backend) != nil {
				return ""
			}
			return why
		},
		connects: func(name string) bool {
			if p.remote() {
				return false
			}
			backend, err := p.st.Backend(name)
			if err != nil {
				return false
			}
			if p.attached.Load() {
				return backend != "" || profile.RunsElsewhere(cfg.In(name)) != ""
			}
			return backend != "" || p.st.Unreached() != ""
		},
	}
	if seated, ok := p.front.(Seated); ok {
		seated.Seat(seat)
	}

	// move returns the switch to the server at backend, reached through dial, offered while the terminal falls back to its own server.
	move := func(name, backend string, dial func() *connect.Client) func(open []Open) error {
		return func(open []Open) error {
			if why := underWay(ctx, "move"); why != "" {
				return errors.New(why)
			}
			byProfile := map[string][]string{}
			for _, s := range open {
				byProfile[s.Profile] = append(byProfile[s.Profile], s.ID)
			}
			conn := dial()
			if len(byProfile) == 0 {
				if err := serverserver.Ping(ctx, conn); err != nil {
					return wrapBackendError(err, backend)
				}
			}
			remote := sessionsv1connect.NewSessionServiceClient(conn)
			for profileName, ids := range byProfile {
				listed, err := remote.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{
					Profile: profileName, Ids: ids,
					IncludeArchived: true, IncludeHidden: true, IncludeChildren: true,
					IncludeEmpty: true, IncludeOwned: true, IncludePinned: true,
				}})
				if connect.CodeOf(err) == connect.CodeNotFound || err == nil && len(listed.GetSessions()) < len(ids) {
					return errors.New("The server at " + state.Address(backend) + " does not have the locally open sessions. Close their " +
						"windows to move.")
				}
				if err != nil {
					return wrapBackendError(err, backend)
				}
			}
			p.move(name)
			return nil
		}
	}

	// opens reports that the arguments open a window; completing marks a shell completion run, which never looks for a server.
	completing, opens := cli.Completing(args), false
	// saved is the server the last join found saved for its profile, and watching starts the look for an unreached server to answer
	// again, which only a window needs.
	saved, watching := "", func() {}
	p.joinFn = func(ctx context.Context, name string, again bool) (*connect.Client, string, error) {
		if *recheck != nil {
			(*recheck)()
			*recheck = nil
		}
		watching = func() {}
		// The frontend that ran on the last join's connection has returned and nothing watches over it, so the connection is closed
		// before this join opens one of its own.
		p.unjoin()
		p.reached(func(reach *Reach) { reach.Fell, reach.Answers, reach.Move = "", false, nil })
		backend, err := p.st.Backend(name)
		if err != nil {
			return nil, "", err
		}
		saved = backend
		window.Use(name)
		conn, unreached := client.InProcess(p.Server.Services, window), ""
		dial := func() *connect.Client { return client.Remote(backend, window, cfg.In(name).Getenv) }
		local := ""
		if backend == "" && !completing {
			// Attach to the server of this settings folder when one serves it, so the terminal views its sessions instead of serving them
			// a second time in this process. Only a window asks the service manager to start a stopped server service.
			if found, address, said := p.localServer(ctx, window, again || opens); found != nil {
				conn, local = found, address
				dial = func() *connect.Client { return found }
			} else {
				router.Tell("", said)
			}
		}
		if backend != "" {
			if !completing {
				// Reaching the server can take a while, so logs are kept and network settings followed from here.
				p.lg.Upkeep()
				p.nw.Follow()
			}
			if err := p.st.Reach(ctx, name, backend); err != nil {
				unreached = err.Error()
			} else {
				remote := client.Remote(backend, window, cfg.In(name).Getenv)
				if carried := os.Getenv(config.WindowVariable); carried != "" && !again && pickedBy == config.ProfileVariable {
					window.Use(carried)
				}
				if err := window.Settle(ctx, remote); err != nil {
					unreached = wrapBackendError(err, backend).Error()
					window.Use(name)
				} else {
					conn = remote
				}
			}
		}
		on := cmp.Or(backend, local)
		if unreached != "" {
			on = ""
		}
		held := ""
		if again && on != "" && p.st.Running() == "" {
			if held = underWay(ctx, "move"); held == "" && !letGo(ctx) {
				held = cmp.Or(underWay(ctx, "move"), "The local server is busy. Wait for it to finish, then move.")
			}
			if held != "" {
				conn, on = client.InProcess(p.Server.Services, window), ""
				window.Use(name)
			}
		}
		isLocal := on != "" && on == local
		p.attached.Store(isLocal)
		p.share.mu.Lock()
		p.st.Connected(name, on, cmp.Or(unreached, held), isLocal)
		if on != "" || unreached != "" || held != "" {
			p.rn.Schedules(false)
		}
		p.share.mu.Unlock()
		p.reached(func(reach *Reach) { reach.Profile, reach.Server, reach.Local = name, on, isLocal })
		here.SetProfile(name)
		if !completing {
			proc.Retitle(proc.Title{Profile: window.Profile()})
		}
		speak(ctx, conn)
		if held != "" {
			target := cmp.Or(backend, local)
			p.reached(func(reach *Reach) {
				reach.Fell, reach.Answers, reach.Move = state.Address(target), true, move(name, target, dial)
			})
		}
		if unreached != "" {
			p.reached(func(reach *Reach) {
				reach.Fell, reach.Answers, reach.Move = state.Address(backend), false, move(name, backend, dial)
			})
			watching = func() {
				watch, stop := context.WithCancel(ctx)
				var looking sync.WaitGroup
				*recheck = func() {
					stop()
					looking.Wait()
				}
				looking.Go(func() {
					tick := time.NewTicker(serverRecheck)
					defer tick.Stop()
					for {
						select {
						case <-watch.Done():
							return
						case <-tick.C:
						}
						asked, done := context.WithTimeout(watch, serverAsk)
						answered := p.st.Reach(asked, name, backend) == nil
						done()
						if answered && watch.Err() == nil {
							p.reached(func(reach *Reach) { reach.Answers = reach.Fell != "" })
							return
						}
					}
				})
			}
			if again {
				// A window joins again, so it looks for the server to answer at once.
				watching()
				watching = func() {}
			}
		}
		switch {
		case held != "":
			return conn, held, nil
		case unreached != "":
			return conn, unreached + " Using the local server until the remote server responds again.", nil
		case again && on != "":
			return conn, "Connected to server at " + state.Address(on) + " for profile " + name + ".", nil
		case again:
			return conn, "Profile " + name + " uses the local server.", nil
		}
		return conn, "", nil
	}

	p.st.OnChange(func(name string) {
		if name == p.st.Profile() {
			p.move(name)
		}
	})

	args, p.launchGiven = p.ln.Take(args)
	opens = opensWindow(args)
	// Always close the latest local-host connection once the command or window finishes.
	defer p.unjoin()
	conn, said, err := p.joinFn(ctx, cfg.Profile(), false)
	if err != nil {
		return err
	}
	p.joinedMsg = said
	// Pass resolved language and window context to launch handlers for localized errors and window profile settlement.
	launchCtx := client.WithWindow(lang.With(ctx, spoken), window)
	opening := func() {
		p.activate()
		watching()
	}
	if launched, err := sessionscli.Launch(launchCtx, conn, cfg.Dir(), args, p.launchGiven, opening, p.launchSession); launched {
		if err != nil && p.st.Unreached() != "" {
			msg := err.Error()
			if failure, ok := errors.AsType[*connect.Error](err); ok {
				msg = failure.Message()
			}
			return errors.New(p.st.Unreached() + " " + msg)
		}
		return wrapBackendError(err, p.st.Running())
	}

	router.SwitchToCommand()
	backend := p.st.Running()
	if p.st.Unreached() != "" {
		// A command runs on the saved server it could not reach, so it never looks for that server to answer again.
		backend = saved
		conn = client.Remote(backend, window, cfg.Getenv)
		p.attached.Store(false)
		p.st.Connected(cfg.Profile(), backend, "", false)
		p.reached(func(reach *Reach) { reach.Profile, reach.Server, reach.Local = cfg.Profile(), backend, false })
	}
	p.c.Launch(p.ln.Flags(), p.launchGiven)
	// Register server command for CLI help; it only runs if preceded by a launch flag.
	p.c.Serve(func(context.Context) error { return errServerArgs })

	command := lang.With(client.WithWindow(ctx, window), spoken)
	if backend == "" {
		command = cli.WithOwnServer(command)
	}
	p.c.Activating(func() {
		p.activate()
		if backend != "" {
			return
		}
		// A command on this process's own server arms the secret stores, offers to import another agent's setup where this process tells
		// its notices, and declares itself to that server only once it runs.
		p.sc.Serve(p.Server.Notices)
		p.mg.Start(ctx)
		hello(command, conn, false, p.clientInfo())
	})
	if backend != "" {
		// The server this command reaches counts it among its clients while the command lasts.
		hello(command, conn, false, p.clientInfo())
	}
	err = p.c.Run(command, conn, args)
	sessionscli.Told(context.WithoutCancel(ctx), conn, os.Stderr)
	return wrapBackendError(err, backend)
}

// launchSession runs the frontend window inside launch hooks and handles server reconnects.
func (p *Program) launchSession(ctx context.Context, conn *connect.Client) error {
	if p.front == nil {
		p.router.SwitchToCommand()
		return errors.New("This build of icebath does not include the terminal app, so it cannot open a window. Run a command such as " +
			"icebath chat, or use a build with the terminal app.")
	}
	if err := p.self.Update(func(procRec *running.Process) { procRec.Purpose = running.AsWindow }); err != nil {
		log.Warn().Err(err).Msg("Failed to update process purpose to window")
	}
	p.router.Window(p.say)
	p.say(p.joinedMsg)
	defer p.lg.Alone()()
	// The terminals attached to this window hear it is closing once its last run ended.
	defer p.leaveHost()
	around := ctx
	if p.st.Running() == "" {
		// Launch hooks end the sessions they touched only on this process's own server: a terminal viewing the sessions of another server
		// leaves their end to that server.
		around = cli.WithOwnServer(ctx)
	}
	return p.ln.Around(around, conn, p.launchGiven, func(ctx context.Context) error {
		for {
			if p.st.Running() == "" {
				p.sc.Serve(p.Server.Notices)
				// This window tells its own server's notices, so the offer to import another agent's setup appears there.
				p.mg.Start(ctx)
				p.s.Start(ctx)
				// Tell this window, once, which configured models their provider no longer serves.
				p.m.Start()
				p.storing.Store(true)
				p.pr.Worked()
			}
			// Share this window's sessions with the other terminals of its settings folder, or attach to the one that hosts them.
			var err error
			if conn, err = p.host(ctx, conn); err != nil {
				return err
			}
			features := hello(ctx, conn, true, p.clientInfo())
			if p.attached.Load() && slices.Contains(features, gateway.SessionsOnlyFeature) {
				// Start just the runner. The attached server already handles session recovery and store upkeep.
				p.sc.Serve(p.Server.Notices)
				p.rn.Schedules(true)
				p.rn.Start(ctx)
			} else if p.st.Running() == "" {
				p.localSchedules(ctx)
			}
			offered, stopOffer := context.WithCancel(ctx)
			var offering sync.WaitGroup
			if p.st.Running() != "" && !p.attached.Load() && client.Bridged(features) {
				offering.Go(func() { p.computer.serve(offered, conn) })
			}
			if p.st.Running() != "" || p.attached.Load() {
				// The window runs on another process's server, which asks it for what only the window's own process can say.
				p.answer(offered, conn, &offering)
			}
			following := p.follow(ctx, conn)
			err = p.run(ctx, conn)
			following()
			stopOffer()
			offering.Wait()
			again, ok := errors.AsType[*Rejoin](err)
			if !ok {
				return err
			}
			var said string
			if conn, said, err = p.joinFn(ctx, again.Profile, true); err != nil {
				return err
			}
			p.sayJoined(said)
		}
	})
}
