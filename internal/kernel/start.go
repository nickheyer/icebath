package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/running"
	serverserver "github.com/nickheyer/icebath/v2/internal/server/server"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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

// errServerArgs refuses a server start with arguments. main.go runs icebath server ahead of the command line, so the command line's
// server command runs only when a launch flag came before server, and that start gets the same refusal. Every process that serves then
// goes through the serving branch of Start, under the startup watchdog that main.go armed for it
var errServerArgs = errors.New("icebath server takes no arguments.\nUsage: icebath server")

// Start runs icebath as a server, as a frontend's window, or as a command according to opts, and releases resources on exit. The frontend
// is the program a user works in. A nil frontend serves and runs commands, and a launch that wants a window fails with a sentence that
// says this build has no terminal app.
func (p *Program) Start(opts RunOptions, front Frontend) (err error) {
	ctx := p.ctx
	args, dir, serving, boot, picked, by := opts.Args, opts.Dir, opts.Serving, opts.Boot, opts.Picked, opts.PickedBy
	p.front = front

	kill := func() {
		p.tm.KillForeground(true)
		p.lg.Spill()
	}
	p.ln.Signaled(ctx, kill)
	if serving {
		p.lg.Serves()
	}

	var here *install.Presence
	var recheck context.CancelFunc
	defer func() {
		// A start that ends before it serves leaves its cleanup to the exit watchdog, so the startup watchdog never ends a stopping process
		// with the restart code
		launch.StartupOf(ctx).Disarm()
		if recheck != nil {
			recheck()
		}
		p.ln.Cleaning(kill)
		if left := errors.Join(p.Stop(), here.Close(), p.self.Close()); left != nil {
			err = errors.Join(err, left)
		}
	}()

	if err := p.Server.Become(p.pr.Hand(ctx, boot)); err != nil {
		return err
	}
	if boot.Marked {
		p.Config.Seed(boot.Defaults, profile.Default)
	}

	completing := cli.Completing(args)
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
		exe, _ := os.Executable()
		record, err := running.Join(dir, running.Process{
			Key: running.NewKey(), Purpose: purpose, Install: install.ID(),
			Program: fsx.Resolved(exe), Version: install.Running().Version,
			Start: picked, Spawner: terminal.SpawnedBy(),
		})
		if err != nil {
			return fmt.Errorf("icebath could not add its record to the process list in %s, so it can't run sessions there: %w", dir, err)
		}
		p.self = record
		p.pr.Running(p.self)
		p.tm.Running(p.self)
		p.s.Running(p.self)
		// The memory watch keeps the host memory pressure in this process's record and records its memory exit there
		p.di.Running(p.self)
		// The startup watchdog writes its exit code and reason, with the host memory pressure as it fires, into this process's record before
		// it ends a stalled server start
		launch.StartupOf(ctx).Recording(p.di.Exiting)
	}

	if err := p.pr.Load(ctx, picked, by, os.Stderr); err != nil {
		return err
	}
	if serving {
		// The startup watchdog settings apply once the settings load, and a variable in the environment wins over its setting
		launch.StartupOf(ctx).Configure(p.Config)
	}
	if err := p.self.Update(func(procRec *running.Process) { procRec.Start = p.Config.Profile() }); err != nil {
		log.Warn().Err(err).Msg("The profile this process started on could not be written into its record")
	}

	p.Server.Limit()
	defer p.console()()
	p.st.Waiting(func() time.Duration { return p.Config.GetDuration(appconfig.StartupWait) })
	p.lg.Open()
	p.di.Start()

	purpose := install.Window
	if serving {
		purpose = install.Server
	}
	p.mo.As(purpose)
	proc.Retitle(proc.Title{Server: serving, Profile: p.Config.Profile()})

	if !completing {
		var unseen error
		here, unseen = install.Present(install.Announce{
			Key: p.self.Key(), Purpose: purpose, Settings: dir,
			Profile: p.Config.Profile(), Started: terminal.StartTime,
		}, p.pr.Busy, p.end)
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
		p.up.Attend(here)
		p.others.Presence(here)
		p.mg.Start()
	}

	serve := func(ctx context.Context) error {
		p.Server.Adopt()
		if err := p.self.Update(func(procRec *running.Process) { procRec.Purpose = running.AsServer }); err != nil {
			log.Warn().Err(err).Msg("This process could not say in its record that it serves")
		}
		p.sc.Serve(p.Server.Notices)
		p.rn.Schedules(true)
		p.tm.Outlive()
		p.ap.Serve()
		p.rn.Serve()
		p.s.Start(ctx)
		p.storing.Store(true)
		p.pr.Worked()
		return p.Server.Serve(ctx)
	}

	if serving {
		if len(args) > 1 {
			return errServerArgs
		}
		defer sessionscli.Told(context.WithoutCancel(ctx), client.InProcess(p.Server.Services, nil), os.Stderr)
		p.fr.Unattended(ctx)
		// A server that restarts in a tight loop waits a backoff before it serves, and the startup watchdog counts the wait as progress
		p.ln.Storm(ctx)
		return serve(ctx)
	}

	return p.runWindowOrCommand(ctx, args, by, opts.Yolo, here, router, &recheck)
}

// getenv reads an environment variable for work this terminal does itself. On this terminal's own server it reads the profile's value,
// where an empty profile means the window's profile. On another computer's server it reads this computer's value
func (p *Program) getenv(profileName, name string) string {
	if p.st.Running() != "" {
		return p.Config.Computer(name)
	}
	return p.Config.EnvOf(cmp.Or(profileName, p.window.Profile()), name)
}

// used reads the value in use for a setting on the window's profile, as YAML. A key without a value reads as null
func used(ctx context.Context, settings configv1connect.ConfigServiceClient, key string) (string, error) {
	response, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Raw: true})
	if err != nil {
		return "", fmt.Errorf("the setting %s could not be read: %w", key, err)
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
	here *install.Presence,
	router *WarningRouter,
	recheck *context.CancelFunc,
) error {
	cfg := p.Config
	window := client.NewWindow(cfg.Profile())
	window.Yolo(yolo)
	window.Pings(serverserver.Ping)
	// Requests wait for the time the setting gives even when no frontend asks the user about a late answer
	window.Waits(func() time.Duration { return cfg.GetDuration(appconfig.RequestWait) }, nil)
	p.window = window

	var spoken *lang.Language
	speak := func(ctx context.Context, conn *connect.Client) {
		local := cfg
		if p.st.Running() == "" && cfg.Exists(window.Profile()) {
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
			return strs.And(parts) + " on this terminal's own server. Stop them or let them finish, then " + then + "."
		case p.pr.Busy() != "":
			return "This terminal's own server is busy. Let it finish, then " + then + "."
		}
		return ""
	}

	seat := &Terminal{
		window: window,
		getenv: p.getenv,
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
			if p.st.Running() != "" {
				return false
			}
			backend, err := p.st.Backend(name)
			return err == nil && (backend != "" || p.st.Unreached() != "")
		},
	}
	if seated, ok := p.front.(Seated); ok {
		seated.Seat(seat)
	}

	move := func(name, backend string) func(open []Open) error {
		return func(open []Open) error {
			if why := underWay(ctx, "move"); why != "" {
				return errors.New(why)
			}
			byProfile := map[string][]string{}
			for _, s := range open {
				byProfile[s.Profile] = append(byProfile[s.Profile], s.ID)
			}
			remote := sessionsv1connect.NewSessionServiceClient(client.Remote(backend, window, cfg.In(name).Getenv))
			for profileName, ids := range byProfile {
				listed, err := remote.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{
					Profile: profileName, Ids: ids,
					IncludeArchived: true, IncludeHidden: true, IncludeChildren: true,
					IncludeEmpty: true, IncludeOwned: true, IncludePinned: true,
				}})
				if connect.CodeOf(err) == connect.CodeNotFound || err == nil && len(listed.GetSessions()) < len(ids) {
					return errors.New("The server at " + state.Address(backend) + " does not keep the sessions open here. Close their " +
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

	p.joinFn = func(ctx context.Context, name string, again bool) (*connect.Client, string, error) {
		if *recheck != nil {
			(*recheck)()
			*recheck = nil
		}
		p.reached(func(reach *Reach) { reach.Fell, reach.Answers, reach.Move = "", false, nil })
		backend, err := p.st.Backend(name)
		if err != nil {
			return nil, "", err
		}
		window.Use(name)
		conn, unreached := client.InProcess(p.Server.Services, window), ""
		if backend != "" {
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
		on := backend
		if unreached != "" {
			on = ""
		}
		held := ""
		if again && on != "" && p.st.Running() == "" {
			if held = underWay(ctx, "move"); held == "" && !letGo(ctx) {
				held = cmp.Or(underWay(ctx, "move"), "This terminal's own server is busy. Let it finish, then move.")
			}
			if held != "" {
				conn, on = client.InProcess(p.Server.Services, window), ""
				window.Use(name)
			}
		}
		p.st.Connected(name, on, cmp.Or(unreached, held))
		p.reached(func(reach *Reach) { reach.Profile, reach.Server = name, on })
		here.SetProfile(name)
		proc.Retitle(proc.Title{Profile: window.Profile()})
		p.rn.Schedules(backend == "")
		speak(ctx, conn)
		if held != "" {
			p.reached(func(reach *Reach) {
				reach.Fell, reach.Answers, reach.Move = state.Address(backend), true, move(name, backend)
			})
		}
		if unreached != "" {
			p.reached(func(reach *Reach) {
				reach.Fell, reach.Answers, reach.Move = state.Address(backend), false, move(name, backend)
			})
			var watch context.Context
			watch, *recheck = context.WithCancel(ctx)
			go func() {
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
			}()
		}
		switch {
		case held != "":
			return conn, held, nil
		case unreached != "":
			return conn, unreached + " This terminal uses its own server until that one answers again.", nil
		case again && on != "":
			return conn, "This terminal now uses the server at " + state.Address(on) + ", which " + name + " is set to use.", nil
		case again:
			return conn, name + " has no server set, so this terminal now uses its own server.", nil
		}
		return conn, "", nil
	}

	p.st.OnChange(func(name string) {
		if name == p.st.Profile() {
			p.move(name)
		}
	})

	args, p.launchGiven = p.ln.Take(args)
	conn, said, err := p.joinFn(ctx, cfg.Profile(), false)
	if err != nil {
		return err
	}
	p.joinedMsg = said
	// Launch registrants word their failures in the user's language
	if launched, err := sessionscli.Launch(lang.With(ctx, spoken), conn, cfg.Dir(), args, p.launchSession); launched {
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
		if *recheck != nil {
			(*recheck)()
		}
		if backend, err = p.st.Backend(cfg.Profile()); err != nil {
			return err
		}
		conn = client.Remote(backend, window, cfg.Getenv)
		p.st.Connected(cfg.Profile(), backend, "")
		p.reached(func(reach *Reach) { reach.Profile, reach.Server = cfg.Profile(), backend })
	}
	if backend == "" {
		p.sc.Serve(p.Server.Notices)
	}
	p.c.Launch(p.ln.Flags(), p.launchGiven)
	// The command line lists icebath server for its help. Its server command runs only after a launch flag that came before server, and
	// it refuses that start
	p.c.Serve(func(context.Context) error { return errServerArgs })

	command := lang.With(client.WithWindow(ctx, window), spoken)
	if backend == "" {
		command = cli.WithOwnServer(command)
	}
	err = p.c.Run(command, conn, args)
	sessionscli.Told(context.WithoutCancel(ctx), conn, os.Stderr)
	return wrapBackendError(err, backend)
}

// launchSession runs the frontend's window on the connection, inside the work that launch registrants do around it. A move to another
// profile's server connects again and runs the frontend once more. A run with no frontend fails with a sentence about the missing
// terminal app
func (p *Program) launchSession(ctx context.Context, conn *connect.Client) error {
	if p.front == nil {
		p.router.SwitchToCommand()
		return errors.New("This build of icebath has no terminal app, so it can't open a window. Run a command such as icebath chat, or " +
			"use a build with the terminal app.")
	}
	if err := p.self.Update(func(procRec *running.Process) { procRec.Purpose = running.AsWindow }); err != nil {
		log.Warn().Err(err).Msg("This terminal could not say in its record that it runs a window")
	}
	p.router.Window(p.say)
	p.say(p.joinedMsg)
	defer p.lg.Alone()()
	return p.ln.Around(ctx, conn, p.launchGiven, func(ctx context.Context) error {
		for {
			if p.st.Running() == "" {
				p.sc.Serve(p.Server.Notices)
				p.s.Start(ctx)
				p.storing.Store(true)
				p.pr.Worked()
			}
			err := p.run(ctx, conn)
			again, ok := errors.AsType[*Rejoin](err)
			if !ok {
				return err
			}
			var said string
			if conn, said, err = p.joinFn(ctx, again.Profile, true); err != nil {
				return err
			}
			p.say(said)
		}
	})
}
