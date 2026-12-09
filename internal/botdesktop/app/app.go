// Package app draws the Desktop page in the settings menu: the profile's hidden agent desktop, its state as a sentence, the acts that apply
// to the desktop at the moment (start and stop, take control and give it back, a screenshot, install its programs, choose its sandbox
// image), and its options.
package app

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	botdesktopconfig "github.com/nickheyer/icebath/v2/internal/botdesktop/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	botdesktopv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Desktop page ID. The settings menu opens this page for the desktop settings area.
const Screen = "desktop"

// subcommands lists the words accepted after /desktop.
const subcommands = "status, start, stop, take, release, shot, install, switch or keep"

// The act constants identify the agent desktop actions. Each act has a row on the page while the act applies.
const (
	actStart   = "start"
	actStop    = "stop"
	actTake    = "take"
	actRelease = "release"
	actShot    = "shot"
	actInstall = "install"
	actSwitch  = "switch"
	actKeep    = "keep"
)

// actTitles maps each act to the title on its row.
var actTitles = map[string]string{actStart: "Start", actStop: "Stop", actTake: "Take", actRelease: "Release", actShot: "Screenshot",
	actInstall: "Install", actSwitch: "Switch", actKeep: "Keep"}

type screens struct {
	mu sync.Mutex
	// Random ID that this app sends when it takes control of the desktop. It stays the same for the app's life, so only this app can give
	// back the control it took
	viewer string
}

func Register(host *app.App) {
	host.Register(&screens{})
}

func (s *screens) id() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewer == "" {
		s.viewer = strs.Token(16)
	}
	return s.viewer
}

func (s *screens) Screens(conn *connect.Client) []tui.Screen {
	service := botdesktopv1connect.NewDesktopServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   80,
		Title:   "Desktop",
		Short:   "Start, stop or take over the agent desktop",
		Slash:   []string{"desktop"},
		Aliases: []string{"screen"},
		Usage:   "[status|start|stop [force]|take [reason]|release [force]|shot|install|switch|keep] [@profile]",
		Area:    botdesktopconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			v := &view{kit: kit, service: service, settings: settings, profile: name, viewer: s.id()}
			return v.open(strings.TrimSpace(rest))
		},
	}}
}

type view struct {
	kit      *tui.Kit
	service  botdesktopv1connect.DesktopServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	viewer   string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	status   *botdesktopv1.Screen
	loaded   bool
	err      error
	// Number of desktop states that the page has stored from a read, an act or the watch. A read that answers after a newer state was
	// stored leaves the newer state in place
	taken uint64
	// Ends the desktop watch when the page leaves the screen. It is nil while no watch runs
	stop context.CancelFunc
	// reading is the number of the busy note that a reread shows until both reads answer
	reading int
}

// row is a page row: an act that applies now, or an option.
type row struct {
	act     string
	setting *configv1.Setting
}

func (v *view) open(argument string) tea.Cmd {
	var shown []row
	v.list = cards.NewList(v.kit.Env, cards.ListSpec{
		Title:   "Desktop",
		Glyph:   v.kit.Env.Theme.Glyphs.Terminal,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"A hidden desktop where the agent can open programs and click around."}
		},
		Status:  v.stateWords,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = v.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				if r.setting != nil {
					cells[i] = v.options.Cells(r.setting)
					continue
				}
				cells[i] = []string{actTitles[r.act], "", ""}
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			if r := shown[i]; r.setting != nil {
				return v.options.Detail(r.setting)
			}
			return v.detail(shown[i].act)
		},
		Facts: func(i int) []render.Fact {
			if r := shown[i]; r.setting != nil {
				return v.options.Facts(r.setting)
			}
			return v.facts(shown[i].act)
		},
		Empty: func() string { return tui.Waiting(v.loaded, v.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
		// When the page returns to the screen after leaving it, which ended its watch, the page reads the desktop again and starts a new watch
		OnFocus: func(*cards.List) tea.Cmd {
			if v.hub == nil || v.stop != nil {
				return nil
			}
			v.follow()
			return v.load(nil)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if r := shown[i]; r.setting != nil {
				return v.options.Hints(r.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: strings.ToLower(actTitles[shown[i].act])}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if r := shown[i]; r.setting != nil {
					return v.options.Change(r.setting)
				}
				return v.do(shown[i].act, false, "")
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return v.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return v.reread() },
		},
	})
	v.list.ToggleDetail()
	hub, cmd := v.kit.Show(Screen, v.list)
	v.hub = hub
	v.options = configapp.NewRows(v.kit, hub, v.settings, v.profile)
	v.options.Watch(v.list)
	v.hub.OnClose(func() tea.Cmd {
		if v.stop != nil {
			v.stop()
			v.stop = nil
		}
		return nil
	})
	v.follow()
	return tea.Batch(cmd, v.load(func() tea.Cmd { return v.run(argument) }))
}

// Watches the desktop until the page leaves the screen
func (v *view) follow() {
	var watched context.Context
	watched, v.stop = context.WithCancel(v.kit.Env.Ctx)
	v.watch(watched)
}

// run runs the act that the command argument selects. For the status word, the page only shows the state.
func (v *view) run(argument string) tea.Cmd {
	fields := strings.Fields(argument)
	if len(fields) == 0 {
		return nil
	}
	force := len(fields) > 1 && strings.EqualFold(fields[1], "force")
	switch action := strings.ToLower(fields[0]); action {
	case "status":
		return nil
	case actStart, actStop, actShot, actInstall, actSwitch, actKeep, actRelease:
		return v.do(action, force, "")
	case actTake:
		return v.do(action, false, strings.Join(strings.Fields(argument)[1:], " "))
	}
	return v.hub.Fail("There is no /desktop " + fields[0] + ". It takes " + subcommands + ".")
}

// stateWords returns the desktop's state in a few words for the frame's trailer, and nothing before the state is known.
func (v *view) stateWords() string {
	switch s := v.status; {
	case s == nil:
		return ""
	case s.GetRunning() && human(s):
		return "Running, a human has control"
	case s.GetRunning():
		return "Running"
	case s.GetImageSwitch() != nil:
		return "Stopped: the sandbox has no desktop"
	case !s.GetSupported():
		return "Linux only"
	case !s.GetInstalled() && !sandboxed(s):
		return "Not installed"
	}
	return "Stopped"
}

// State of the desktop as a sentence
func (v *view) state(s *botdesktopv1.Screen) string {
	t := v.kit.Env.Theme
	switch {
	case s.GetRunning() && human(s) && s.GetLease().GetReason() != "":
		return render.Good("Running. A human has control ("+s.GetLease().GetReason()+"), and the agent waits.", t)
	case s.GetRunning() && human(s):
		return render.Good("Running. A human has control, and the agent waits.", t)
	case s.GetRunning():
		return render.Good("Running. The agent is in control.", t)
	case s.GetImageSwitch() != nil:
		return render.Warm("Stopped. The sandbox runs "+s.GetImageSwitch().GetCurrentImage()+", which has no desktop.", t)
	case !s.GetSupported():
		return render.Bad("Can't run here. The agent desktop runs only on Linux.", t)
	case !s.GetInstalled() && !sandboxed(s):
		return render.Warm("Not installed. It needs "+lacking(s.GetMissing())+".", t)
	}
	return "Stopped. It starts when a tool needs a screen while Autostart is on, or when you start it."
}

// Whether a user drives the desktop
func human(s *botdesktopv1.Screen) bool { return s.GetLease().GetHolder() == "human" }

// sandboxed reports whether the desktop runs in the sandbox that runs the agent's commands, where the sandbox image provides its programs.
func sandboxed(s *botdesktopv1.Screen) bool { return strings.HasPrefix(s.GetPlacement(), "terminal") }

// acts returns the acts that apply to the desktop in its current state, with a row for each act.
func (v *view) acts() []string {
	s := v.status
	switch {
	case s == nil:
		return nil
	case s.GetRunning() && human(s):
		return []string{actRelease, actShot, actStop}
	case s.GetRunning():
		return []string{actTake, actShot, actStop}
	case s.GetImageSwitch() != nil:
		return []string{actSwitch, actKeep}
	case !s.GetSupported():
		return nil
	case !s.GetInstalled() && !sandboxed(s):
		return []string{actInstall}
	}
	return []string{actStart}
}

func (v *view) rows() []row {
	if !v.loaded || v.err != nil {
		return nil
	}
	var rows []row
	for _, act := range v.acts() {
		rows = append(rows, row{act: act})
	}
	everyday, advanced := v.options.Section(botdesktopconfig.Key)
	for _, setting := range append(everyday, advanced...) {
		rows = append(rows, row{setting: setting})
	}
	return rows
}

// detail returns the lines under the rows about an act: the desktop's state as a sentence, what keeps it from starting while something
// does, then what the act does.
func (v *view) detail(act string) []string {
	s := v.status
	lines := []string{v.state(s)}
	if blocker := s.GetBlocker(); blocker != "" && !s.GetRunning() {
		lines = append(lines, render.Warm(strs.Full(blocker), v.kit.Env.Theme))
	}
	return append(lines, v.does(act)...)
}

// does returns the line about what an act does.
func (v *view) does(act string) []string {
	s := v.status
	switch act {
	case actStart:
		return []string{"Start the agent desktop now."}
	case actStop:
		return []string{"Hand the desktop back to the agent and stop it."}
	case actTake:
		return []string{"Take control. The agent pauses on the desktop until you give control back."}
	case actRelease:
		return []string{"Return control to the agent so it can resume."}
	case actShot:
		return []string{"Save a screenshot to the image cache."}
	case actInstall:
		return []string{"Install " + lacking(s.GetMissing()) + " with this computer's package manager. It asks for your sudo password."}
	case actSwitch:
		sw := s.GetImageSwitch()
		return []string{"Move the sandbox to " + sw.GetTargetImage() + ", which has a desktop. The files in /root and /workspace carry over."}
	case actKeep:
		sw := s.GetImageSwitch()
		return []string{"Keep the sandbox on " + sw.GetCurrentImage() + ", which has no desktop, and stop asking. The agent desktop can't run there."}
	}
	return nil
}

// facts returns the labeled values about an act's row: the desktop's place and free memory before a start, the running desktop's display,
// size, browser, place and memory, the viewer address while you take control, and the install command.
func (v *view) facts(act string) []render.Fact {
	s := v.status
	switch act {
	case actStart:
		return []render.Fact{{Label: "Runs", Value: where(s)}, {Label: "Memory", Value: memoryWords(s)}}
	case actStop:
		return []render.Fact{{Label: "Display", Value: s.GetDisplay()}, {Label: "Size", Value: s.GetGeometry()},
			{Label: "Browser", Value: s.GetBrowser()}, {Label: "Runs", Value: where(s)}, {Label: "Memory", Value: memoryWords(s)}}
	case actTake:
		return []render.Fact{{Label: "Viewer", Value: s.GetSocket()}}
	case actInstall:
		return []render.Fact{{Label: "Command", Value: s.GetInstallCommand()}}
	}
	return nil
}

// where returns the desktop's place: this computer, or the sandbox that runs the agent's commands. It is empty before the place is known.
func where(s *botdesktopv1.Screen) string {
	backend, ok := strings.CutPrefix(s.GetPlacement(), "terminal:")
	switch {
	case s.GetPlacement() == "":
		return ""
	case !ok, backend == "local":
		return "On this computer"
	}
	return "In the " + cmp.Or(s.GetSandbox(), backend) + " sandbox, with the agent's commands"
}

// memoryWords returns the free memory, out of the memory limit when there is one. It is empty when the free memory is unknown.
func memoryWords(s *botdesktopv1.Screen) string {
	free := s.GetMemoryAvailableMb()
	if free < 0 {
		return ""
	}
	said := memory(free) + " free"
	if limit := s.GetMemoryLimitMb(); limit > 0 {
		said += " out of " + memory(limit)
	}
	return said
}

// Memory in MB in the largest unit that fits
func memory(mb int32) string {
	return strs.Size(float64(mb) * 1024 * 1024)
}

// lacking joins the missing program names into one list, or returns a general phrase when the list is empty.
func lacking(names []string) string {
	if len(names) == 0 {
		return "programs it lacks"
	}
	return strs.And(names)
}

// load reads the desktop and the options side by side, drawing each when it arrives, then runs then after both were read. A failed desktop
// read raises one toast with the reason, unless the option rows failed too and already raised it, and then does not run.
func (v *view) load(then func() tea.Cmd) tea.Cmd {
	waiting := 2
	var failed error
	done := func() tea.Cmd {
		if waiting--; waiting > 0 {
			return nil
		}
		// A reread's busy note ends, and a note for an act started in the meantime stays
		v.hub.Over(v.reading)
		switch {
		case failed != nil && v.options.Err() == nil:
			return v.hub.Fail(strs.Full(lang.Reason(failed)))
		case failed != nil || then == nil:
			return nil
		}
		return then()
	}
	read := v.read(func(err error) tea.Cmd {
		failed = err
		return done()
	})
	return tea.Batch(read, v.options.Load(done))
}

// reread reads the desktop and the options again on the key that asks for it, with a busy note until both are read.
func (v *view) reread() tea.Cmd {
	v.reading = v.hub.Busy("Reading the agent desktop...")
	return v.load(nil)
}

// read reads the desktop state, draws the page again and, when settled is set, passes the read error to settled. A state stored meanwhile
// from an act or the watch is newer than the read answer, so the read leaves that state in place.
func (v *view) read(settled func(err error) tea.Cmd) tea.Cmd {
	ctx, taken, service, name := v.kit.Env.Ctx, v.taken, v.service, v.profile
	return tui.Async(func() func() tea.Cmd {
		status, err := service.Status(ctx, &botdesktopv1.StatusRequest{Profile: name})
		return func() tea.Cmd {
			v.loaded, v.err = true, err
			if err == nil && taken == v.taken {
				v.take(status)
			}
			v.list.Refresh()
			if settled == nil {
				return nil
			}
			return settled(err)
		}
	})
}

// take stores a desktop state as the latest state and counts the store.
func (v *view) take(status *botdesktopv1.Screen) {
	v.status = status
	v.taken++
}

// show stores the status that an act returned and shows a note about what was done, or the reason the act failed.
func (v *view) show(status *botdesktopv1.Screen, err error, note string) tea.Cmd {
	if err != nil {
		return v.hub.Fail(strs.Full(lang.Reason(err)))
	}
	if status != nil {
		v.take(status)
	}
	v.list.Refresh()
	if note == "" {
		return nil
	}
	return v.hub.Done(note)
}

// do runs an act. An act that the desktop does not offer at the moment shows a note and does nothing else.
func (v *view) do(act string, force bool, reason string) tea.Cmd {
	if v.status != nil && !slices.Contains(v.acts(), act) && !(act == actStop && v.status.GetRunning()) && !(act == actRelease && force) {
		return v.hub.Say(actTitles[act]+" does not apply to the agent desktop now.", cards.NoteInfo)
	}
	ctx := v.kit.Env.Ctx
	switch act {
	case actStart:
		v.hub.Busy("Starting the agent desktop...")
		return tui.Async(func() func() tea.Cmd {
			status, err := v.service.Start(ctx, &botdesktopv1.StartRequest{Profile: v.profile})
			return func() tea.Cmd { return v.show(status, err, "The agent desktop is running.") }
		})
	case actStop:
		if !force && human(v.status) {
			v.list.Confirm(cards.Question{Text: "Someone is using the agent desktop. Stopping it ends their work.", Verb: "Stop"},
				func() tea.Cmd { return v.do(actStop, true, "") })
			return nil
		}
		v.hub.Busy("Stopping the agent desktop...")
		return tui.Async(func() func() tea.Cmd {
			reply, err := v.service.Stop(ctx, &botdesktopv1.StopRequest{Profile: v.profile, Force: force})
			return func() tea.Cmd {
				note := "The agent desktop was not running."
				if reply.GetStopped() {
					note = "The agent desktop stopped."
				}
				return v.show(reply.GetStatus(), err, note)
			}
		})
	case actTake:
		v.hub.Busy("Taking the agent desktop over...")
		return tui.Async(func() func() tea.Cmd {
			_, err := v.service.Take(ctx, &botdesktopv1.TakeRequest{Profile: v.profile, Viewer: v.viewer, Reason: reason})
			return func() tea.Cmd {
				if err != nil {
					return v.show(nil, err, "")
				}
				return tea.Batch(v.hub.Done("You control the agent desktop now, and the agent pauses until you give control back."), v.read(nil))
			}
		})
	case actRelease:
		v.hub.Busy("Returning control...")
		return tui.Async(func() func() tea.Cmd {
			_, err := v.service.Release(ctx, &botdesktopv1.ReleaseRequest{Profile: v.profile, Viewer: v.viewer, Force: force})
			return func() tea.Cmd {
				if err != nil {
					return v.show(nil, err, "")
				}
				return tea.Batch(v.hub.Done("The agent controls its desktop again."), v.read(nil))
			}
		})
	case actShot:
		v.hub.Busy("Taking a screenshot of the agent desktop...")
		return tui.Async(func() func() tea.Cmd {
			reply, err := v.service.Thumbnail(ctx, &botdesktopv1.ThumbnailRequest{Profile: v.profile})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return v.show(nil, err, "")
				case reply.GetSuppressed() != "":
					return v.hub.Say("Someone is using the agent desktop, so screenshots are off until control returns.", cards.NoteInfo)
				case reply.GetPath() == "":
					return v.hub.Say("Start the agent desktop before taking a screenshot.", cards.NoteInfo)
				}
				done := v.hub.Done("Saved a screenshot of the agent desktop to " + reply.GetPath() + ".")
				if len(reply.GetData()) == 0 || v.kit.Env.Graphics == nil {
					return done
				}
				// The screenshot shows on its own page, drawn the way the terminal draws images, and the toast says where it was saved
				return tea.Batch(done, v.hub.Push(cards.NewPage(v.kit.Env, cards.PageSpec{Title: "Screenshot", Key: Screen + ".shot",
					Picture: v.kit.Env.Graphics.Picture(reply.GetData()), Lines: func(int) []string { return nil }})))
			}
		})
	case actInstall:
		return v.install()
	case actSwitch, actKeep:
		if act == actSwitch {
			v.hub.Busy("Moving the sandbox to " + v.status.GetImageSwitch().GetTargetImage() + "...")
		} else {
			v.hub.Busy("Keeping the sandbox on " + v.status.GetImageSwitch().GetCurrentImage() + "...")
		}
		return tui.Async(func() func() tea.Cmd {
			reply, err := v.service.Switch(ctx, &botdesktopv1.SwitchRequest{Profile: v.profile, Approve: act == actSwitch})
			return func() tea.Cmd {
				note := "The sandbox now runs " + reply.GetImage() + ", which has a desktop, from its next start."
				if act == actKeep {
					note = "The sandbox keeps " + reply.GetImage() + ", which has no desktop."
				}
				return v.show(reply.GetStatus(), err, note)
			}
		})
	}
	return nil
}

// ended sets the toast note at the end of the install page: the programs are installed, or the reason the install did not finish. After a
// failure, the toast also points to the log file with the full package manager output and offers to copy the log path.
func ended(done *botdesktopv1.InstallDone, outcome *tui.Outcome) {
	switch code := done.GetCode(); code {
	case 0:
		outcome.Note = "The agent desktop's programs are installed."
	case -1:
		outcome.Note, outcome.Info = cmp.Or(done.GetReason(), "The install was cancelled."), true
	default:
		outcome.Note, outcome.Problems = cmp.Or(done.GetReason(), "The install failed with exit code "+strconv.Itoa(int(code))+"."), true
		if log := done.GetLog(); log != "" {
			outcome.Note += " The full output is in " + log + "."
			outcome.Made, outcome.MadeWhat = log, "log"
		}
	}
}

// install installs the programs on a job page. Its status shows each full line the package manager prints, it asks for the sudo password in
// its own form field, and the install continues to the end when the page is closed.
func (v *view) install() tea.Cmd {
	var done *botdesktopv1.InstallDone
	return v.kit.Job(v.hub, "Install", func(out tui.Output) tui.Outcome {
		out.Status("Starting the install")
		stream, err := v.service.Install(v.kit.Env.Ctx, &botdesktopv1.InstallRequest{Profile: v.profile})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		outcome := tui.Stream(stream.Receive, func(event *botdesktopv1.InstallEvent, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *botdesktopv1.InstallEvent_Command:
				out.Line("Installing with "+kind.Command, tui.ToneDim)
				out.Status("Installing")
			// Each package manager output line is the progress, and the server keeps the full output in a log when the install fails
			case *botdesktopv1.InstallEvent_Line:
				if text := strs.Line(kind.Line); text != "" {
					out.Status("Installing: " + text)
				}
			case *botdesktopv1.InstallEvent_Password:
				out.Status("Waiting for the sudo password")
				v.kit.Apply(func() tea.Cmd { return v.password(kind.Password) })
			case *botdesktopv1.InstallEvent_Done:
				done = kind.Done
				ended(done, outcome)
			}
		})
		if outcome.Err == nil && done == nil {
			outcome.Err = errors.New("Installation ended without a result.")
		}
		return outcome
	}, func() tea.Cmd {
		if status := done.GetStatus(); status != nil {
			v.take(status)
		}
		v.list.Refresh()
		return nil
	})
}

// password opens a one-field form for the sudo password that the install needs. Cancelling the form sends an empty password, which stops
// the install.
func (v *view) password(id string) tea.Cmd {
	answer := func(password string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			_, err := v.service.Password(v.kit.Env.Ctx, &botdesktopv1.PasswordRequest{Id: id, Password: password})
			return func() tea.Cmd {
				if err != nil {
					return v.hub.Fail(strs.Full(lang.Reason(err)))
				}
				return nil
			}
		})
	}
	var form *cards.Form
	form = cards.NewForm(v.kit.Env, cards.FormSpec{
		Title: "Sudo",
		Fields: []cards.Field{{ID: "password", Label: "Password", Kind: cards.FieldSecret, Required: true,
			Help: "The password you type for sudo on this computer. It goes to sudo once and is never kept."}},
		Submit: "Install",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(v.hub.Close(form), answer(values["password"]))
		},
		Cancel: func(*cards.Form) tea.Cmd {
			return tea.Batch(v.hub.Close(form), answer(""))
		},
	})
	return v.hub.Push(form)
}

// watch follows desktop changes until the page closes, and each start, stop and change of control shows when it arrives. When the server
// ends a watch, for example because the server restarted, the page starts a new watch a moment later so it never shows a stale state.
func (v *view) watch(ctx context.Context) {
	go func() {
		for ctx.Err() == nil {
			v.watchOnce(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(rewatch):
			}
		}
	}()
}

// rewatch is the wait before the page starts a new watch after a watch ends.
const rewatch = 2 * time.Second

// watchOnce follows one desktop watch until the watch ends.
func (v *view) watchOnce(ctx context.Context) {
	stream, err := v.service.Watch(ctx, &botdesktopv1.WatchRequest{Profile: v.profile})
	if err != nil {
		return
	}
	defer stream.Close()
	for {
		change, err := stream.Receive()
		if err != nil {
			return
		}
		v.kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil {
				return nil
			}
			switch kind := change.GetKind().(type) {
			case *botdesktopv1.Change_Status:
				v.take(kind.Status)
			case *botdesktopv1.Change_Lease:
				if v.status != nil {
					v.status.Lease = kind.Lease
					v.taken++
				}
			}
			v.list.Refresh()
			return nil
		})
	}
}
