// Package app implements the Desktop screen for managing the agent desktop, its lease, dependencies, and settings.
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

// Screen is the Desktop page ID in the settings menu.
const Screen = "desktop"

// subcommands lists valid arguments for /desktop.
const subcommands = "status, start, stop, take, release, shot, install, switch or keep"

// Action identifiers for rows on the Desktop screen.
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

// actTitles maps each action ID to its row label.
var actTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{actStart: "Start", actStop: "Stop", actTake: "Take", actRelease: "Release", actShot: "Screenshot",
		actInstall: "Install", actSwitch: "Switch", actKeep: "Keep"}
})

type screens struct {
	mu sync.Mutex
	// Stable viewer ID for this app instance, ensuring only this instance can release its human lease.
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
	// Monotonic counter of desktop state updates to discard stale async status reads.
	taken uint64
	// Cancels the active desktop watch stream when the page closes, or nil when inactive.
	stop context.CancelFunc
	// Active refresh notification ID.
	reading int
}

// row represents either an action row or a config setting row.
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
			titles := actTitles()
			for i, r := range shown {
				if r.setting != nil {
					cells[i] = v.options.Cells(r.setting)
					continue
				}
				cells[i] = []string{titles[r.act], "", ""}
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
		// Re-read desktop state and restart the watch when returning to this screen.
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
			return []wm.Hint{{Action: "hub.use", Label: strings.ToLower(actTitles()[shown[i].act])}}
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

// follow starts watching desktop state changes until the screen closes.
func (v *view) follow() {
	var watched context.Context
	watched, v.stop = context.WithCancel(v.kit.Env.Ctx)
	v.watch(watched)
}

// run executes the action specified by the slash command argument.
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
	return v.hub.Fail("Unknown command /desktop " + fields[0] + ". Valid subcommands: " + subcommands + ".")
}

// stateWords returns a short status summary for the frame footer.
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

// state formats a detailed status line for the selected action.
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
		return render.Bad("Unsupported here. The agent desktop runs only on Linux.", t)
	case !s.GetInstalled() && !sandboxed(s):
		return render.Warm("Not installed. Missing "+lacking(s.GetMissing())+".", t)
	}
	return "Stopped. Starts automatically when a tool needs a screen (if Autostart is enabled) or when started manually."
}

// human reports whether a human currently controls the desktop.
func human(s *botdesktopv1.Screen) bool { return s.GetLease().GetHolder() == "human" }

// sandboxed reports whether the desktop runs inside the command sandbox.
func sandboxed(s *botdesktopv1.Screen) bool { return strings.HasPrefix(s.GetPlacement(), "terminal") }

// acts returns the action IDs applicable to the current desktop state.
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

// detail returns the description lines for an action row.
func (v *view) detail(act string) []string {
	s := v.status
	lines := []string{v.state(s)}
	if blocker := s.GetBlocker(); blocker != "" && !s.GetRunning() {
		lines = append(lines, render.Warm(strs.Full(blocker), v.kit.Env.Theme))
	}
	return append(lines, v.does(act)...)
}

// does returns the explanatory sentence for an action row.
func (v *view) does(act string) []string {
	s := v.status
	switch act {
	case actStart:
		return []string{"Start the agent desktop now."}
	case actStop:
		return []string{"Return control to the agent and stop the desktop."}
	case actTake:
		return []string{"Take control. The agent pauses desktop actions until you return control."}
	case actRelease:
		return []string{"Return control to the agent so it can resume."}
	case actShot:
		return []string{"Save a screenshot to the image cache."}
	case actInstall:
		return []string{"Install " + lacking(s.GetMissing()) + " with this computer's package manager (prompts for sudo password)."}
	case actSwitch:
		sw := s.GetImageSwitch()
		return []string{"Switch the sandbox to " + sw.GetTargetImage() + ", which includes a desktop. Files in /root and /workspace are preserved."}
	case actKeep:
		sw := s.GetImageSwitch()
		return []string{"Keep the sandbox on " + sw.GetCurrentImage() + " (no desktop) and dismiss this prompt. The agent desktop cannot run there."}
	}
	return nil
}

// facts returns metadata key-value pairs for an action row.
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

// where formats the desktop's execution location.
func where(s *botdesktopv1.Screen) string {
	backend, ok := strings.CutPrefix(s.GetPlacement(), "terminal:")
	switch {
	case s.GetPlacement() == "":
		return ""
	case !ok, backend == "local":
		return "On this computer"
	}
	return "In the " + cmp.Or(s.GetSandbox(), backend) + " sandbox, with agent commands"
}

// memoryWords formats available and limit memory.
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

// memory formats MiB using human-readable byte units.
func memory(mb int32) string {
	return strs.Size(float64(mb) * 1024 * 1024)
}

// lacking formats missing dependency names or returns a fallback phrase.
func lacking(names []string) string {
	if len(names) == 0 {
		return "required packages"
	}
	return strs.And(names)
}

// load fetches desktop status and config options concurrently, then runs then if both succeed.
func (v *view) load(then func() tea.Cmd) tea.Cmd {
	waiting := 2
	var failed error
	done := func() tea.Cmd {
		if waiting--; waiting > 0 {
			return nil
		}
		// Clear the refresh busy indicator while keeping any action indicator active.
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

// reread refreshes desktop status and config options.
func (v *view) reread() tea.Cmd {
	v.reading = v.hub.Busy("Reading the agent desktop...")
	return v.load(nil)
}

// read fetches desktop status and updates state unless a newer update arrived.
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

// take stores the latest desktop status and increments the state counter.
func (v *view) take(status *botdesktopv1.Screen) {
	v.status = status
	v.taken++
}

// show updates the status and displays the completion or error notification.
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

// do executes an action row, ignoring actions not valid in the current state.
func (v *view) do(act string, force bool, reason string) tea.Cmd {
	if v.status != nil && !slices.Contains(v.acts(), act) && !(act == actStop && v.status.GetRunning()) && !(act == actRelease && force) {
		return v.hub.Say(actTitles()[act]+" does not apply to the agent desktop now.", cards.NoteInfo)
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
				// Display the screenshot on a dedicated page and notify where it was saved.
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
				note := "The sandbox will use " + reply.GetImage() + " (with desktop support) on its next start."
				if act == actKeep {
					note = "The sandbox will stay on " + reply.GetImage() + " (without desktop support)."
				}
				return v.show(reply.GetStatus(), err, note)
			}
		})
	}
	return nil
}

// ended sets the completion summary and optional log copy action after installation.
func ended(done *botdesktopv1.InstallDone, outcome *tui.Outcome) {
	switch code := done.GetCode(); code {
	case 0:
		outcome.Note = "The agent desktop dependencies are installed."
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

// install runs desktop package installation in a job view with live progress and sudo prompt.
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
			// Stream package manager output lines as progress; full logs are saved on failure.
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

// password prompts for the sudo password; cancelling sends an empty password to abort.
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
			Help: "Your sudo password on this computer. Used once and never stored."}},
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

// watch streams desktop state changes and reconnects after stream errors.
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

// Delay before reconnecting a closed watch stream.
const rewatch = 2 * time.Second

// watchOnce reads events from a single Watch stream until it closes.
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
