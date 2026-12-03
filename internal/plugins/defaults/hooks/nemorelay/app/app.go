package app

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	nemorelayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of NeMo Relay
const Screen = nemorelayconfig.Name

const pageContext = "nemorelay"

// How often the page reads how NeMo Relay stands while it is shown, and the lines of its log a look shows
const (
	refresh = 3 * time.Second
	logged  = 200
)

// What a person reads before turning NeMo Relay on
const warning = "NeMo Relay plugins are code you choose. They see every prompt, reply and tool call of this profile, and can change them."

var pageKeys = []keys.Action{
	{ID: "nemorelay.switch", Context: pageContext, Label: "on or off", Doc: "Turn NeMo Relay on or off", Default: []string{"o"}},
	{ID: "nemorelay.edit", Context: pageContext, Label: "edit plugins", Doc: "Edit the plugins file of the profile", Default: []string{"e"}},
	{ID: "nemorelay.keep", Context: pageContext, Label: "keep off", Doc: "Keep a plugin of the file off, or let it run again", Default: []string{"k"}},
	{ID: "nemorelay.restart", Context: pageContext, Label: "restart", Doc: "Start the runtime of NeMo Relay again", Default: []string{"r"}},
	{ID: "nemorelay.reinstall", Context: pageContext, Label: "reinstall", Doc: "Install the runtime of NeMo Relay again", Default: []string{"i"}},
	{ID: "nemorelay.log", Context: pageContext, Label: "log", Doc: "Show the end of the log of the runtime", Default: []string{"l"}},
	{ID: "nemorelay.settings", Context: pageContext, Label: "settings", Doc: "Open the settings of NeMo Relay", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := nemorelayv1connect.NewNemoRelayServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupMore,
		Order:   75,
		Title:   "NeMo Relay",
		Short:   "Your NeMo Relay plugins on what the agent does",
		Slash:   []string{nemorelayconfig.Name},
		Usage:   "[@profile]",
		Actions: pageKeys,
		Where:   map[string]string{pageContext: "NeMo Relay"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open()
		},
	}}
}

// The page of one profile's NeMo Relay, read again while it is shown
type page struct {
	kit     *tui.Kit
	service nemorelayv1connect.NemoRelayServiceClient
	// Profile the page was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	card    *cards.Page
	// How NeMo Relay stood as last read, why it could not be read, and when the first read was asked
	standing *nemorelayv1.Standing
	err      error
	loaded   bool
	asked    time.Time
	// What the last change said, and whether it went
	said     string
	saidWell bool
	watching bool
}

func (p *page) open() tea.Cmd {
	p.asked = time.Now()
	p.card = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "NeMo Relay",
		Key:     Screen,
		Lines:   p.lines,
		Context: pageContext,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"nemorelay.switch":    p.toggle,
			"nemorelay.edit":      func(*cards.Page) tea.Cmd { return p.edit() },
			"nemorelay.keep":      func(*cards.Page) tea.Cmd { return p.keep() },
			"nemorelay.restart":   func(*cards.Page) tea.Cmd { return p.restart() },
			"nemorelay.reinstall": func(*cards.Page) tea.Cmd { return p.reinstall() },
			"nemorelay.log":       func(*cards.Page) tea.Cmd { return p.log() },
			"nemorelay.settings":  func(*cards.Page) tea.Cmd { return p.settings() },
		},
		Hints: func(*cards.Page) []wm.Hint {
			turn := "turn on"
			if p.standing.GetOn() {
				turn = "turn off"
			}
			return []wm.Hint{{Action: "nemorelay.switch", Label: turn}, {Action: "nemorelay.edit", Label: "edit plugins"},
				{Action: "nemorelay.keep", Label: "keep off"}, {Action: "nemorelay.restart", Label: "restart"}, {Action: "nemorelay.log", Label: "log"},
				{Action: "nemorelay.settings", Label: "settings"}}
		},
		Frame: func() (int, bool) {
			if p.loaded {
				return -1, false
			}
			return cards.SpinFrame(p.asked), true
		},
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	return tea.Batch(cmd, p.load(), p.watch())
}

// Words of the phases of the runtime
var phases = map[string]string{"stopped": "Starts with the next message", "installing": "Being installed", "starting": "Starting",
	"running": "Running", "waiting": "Ended, and starts again shortly", "broken": "Can't start"}

// Lines of the page at the width given: whether NeMo Relay is on and how its runtime stands, its plugins, what it did, what its plugins saw
// lately and what went wrong
func (p *page) lines(w int) []string {
	t := p.kit.Env.Theme
	width := max(w, 1)
	wrap := func(text string) []string { return strings.Split(render.Wrap(text, width), "\n") }
	switch {
	case !p.loaded:
		return []string{cards.Spinning("Reading how NeMo Relay stands...", p.asked, t)}
	case p.err != nil && p.standing == nil:
		return wrap(render.Bad("How NeMo Relay stands could not be read. "+tui.Reason(p.err), t))
	}
	s := p.standing
	var lines []string
	switch {
	case !s.GetOn():
		lines = append(lines, render.Dim(t.Glyphs.Hollow+" Off", t))
	case s.GetPhase() == "running" && (s.GetPluginsState() == "failed" || s.GetPluginsState() == "foreign"):
		lines = append(lines, render.Warm(t.Glyphs.Warn+" On, and the plugins are not active", t))
	case s.GetPhase() == "running":
		lines = append(lines, render.Good(t.Glyphs.Live+" On", t))
	case s.GetPhase() == "broken":
		lines = append(lines, render.Bad(t.Glyphs.Fail+" On, and its runtime can't start", t))
	default:
		lines = append(lines, render.Warm(t.Glyphs.Warn+" On, "+strings.ToLower(phases[s.GetPhase()]), t))
	}
	lines = append(lines, "")
	lines = append(lines, wrap(warning)...)
	lines = append(lines, "")
	facts := [][2]string{{"Runtime", phases[s.GetPhase()]}}
	if s.GetRelay() != "" {
		facts = append(facts, [2]string{"Version", fmt.Sprintf("NeMo Relay %s on Python %s, process %d", s.GetRelay(), s.GetPython(), s.GetPid())})
	}
	if s.GetWhy() != "" && s.GetPhase() != "running" {
		facts = append(facts, [2]string{"Why", s.GetWhy()})
	}
	facts = append(facts, [2]string{"Installed", installed[s.GetInstalled()]}, [2]string{"Plugins file", s.GetPluginsFile()})
	if paths := s.GetConfigPaths(); len(paths) > 0 {
		facts = append(facts, [2]string{"Read from", strings.Join(paths, ", ")})
	}
	if s.GetPluginsSaid() != "" && s.GetOn() {
		facts = append(facts, [2]string{"Plugins", s.GetPluginsSaid()})
	}
	for _, fact := range facts {
		lines = append(lines, wrap(render.Dim(fact[0]+": ", t)+fact[1])...)
	}
	if plugins := s.GetPlugins(); len(plugins) > 0 {
		lines = append(lines, "")
		for _, plugin := range plugins {
			var state string
			switch plugin.GetState() {
			case "loaded":
				state = render.Good("loaded", t)
			case "kept_off":
				state = render.Dim("kept off here", t)
			case "refused":
				state = render.Bad("loaded although kept off, so NeMo Relay is not used", t)
			case "failed":
				state = render.Bad("failed: "+plugin.GetFailure(), t)
			case "not_selected":
				state = render.Dim("not selected", t)
			default:
				state = render.Dim("off in the file", t)
			}
			name := plugin.GetName()
			if plugin.GetDynamic() {
				name += " (" + plugin.GetKind() + ")"
			}
			lines = append(lines, wrap(name+": "+state)...)
		}
	}
	if s.GetRestartNeeded() {
		lines = append(lines, "")
		lines = append(lines, wrap(render.Warm(t.Glyphs.Warn+" The plugins file or the plugins kept off changed since NeMo Relay started. "+
			"Press r to start it again with them.", t))...)
	}
	if counts := s.GetCounts(); counts != nil && counts.GetStarts() > 0 {
		lines = append(lines, "")
		lines = append(lines, wrap(render.Dim("Since icebath started: ", t)+fmt.Sprintf("%s, %s, %s, %s, %s", strs.Count(int(counts.GetTools()),
			"tool call"), strs.Count(int(counts.GetModels()+counts.GetStreams()), "model request"), strs.Count(int(counts.GetRefusals()), "refusal"),
			strs.Count(int(counts.GetFallbacks()), "call without Relay"), strs.Count(int(counts.GetExits()), "exit")))...)
	}
	if events := s.GetEvents(); len(events) > 0 {
		lines = append(lines, "", render.Dim("What the plugins saw last:", t))
		for _, event := range events[max(0, len(events)-8):] {
			lines = append(lines, wrap(render.Dim(event.GetKind()+" ", t)+strs.Filled(event.GetName(), event.GetCategory()))...)
		}
	}
	if failures := s.GetFailures(); len(failures) > 0 {
		lines = append(lines, "", render.Dim("What went wrong lately:", t))
		for _, failure := range failures[max(0, len(failures)-5):] {
			at := ""
			if failure.GetAt() != nil {
				at = render.Relative(failure.GetAt().AsTime()) + " "
			}
			lines = append(lines, wrap(render.Warm(at+failure.GetWhat(), t))...)
		}
	}
	if p.said != "" {
		said := render.Good(p.said, t)
		if !p.saidWell {
			said = render.Bad(p.said, t)
		}
		lines = append(lines, "")
		lines = append(lines, wrap(said)...)
	}
	return lines
}

// Words of how the runtime's Python set stands
var installed = map[string]string{"absent": "No, it installs as NeMo Relay is turned on", "current": "Yes, as icebath pins it", "outdated": "Yes, with older pins",
	"broken": "Yes, and it no longer runs", "unsupported": "Can't be installed on this computer"}

// Reads how NeMo Relay stands
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			if err == nil {
				p.standing = got.GetStanding()
			}
			return nil
		}
	})
}

// Reads how NeMo Relay stands every little while, while the page is in view
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(), p.tick())
		}
	})
}

// Steps of a switch or an install as the server streams them
type stepping interface {
	Receive() (*nemorelayv1.SwitchEvent, error)
	Close() error
}

// Runs a stream of steps on a job page, each line shown as it comes and carried on when the page is closed
func (p *page) steps(title string, open func() (stepping, error)) tea.Cmd {
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		stream, err := open()
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		ended := false
		outcome := tui.Stream(stream.Receive, func(event *nemorelayv1.SwitchEvent, outcome *tui.Outcome) {
			if !event.GetDone() {
				out.Line(event.GetLine(), tui.TonePlain)
				return
			}
			ended = true
			if event.GetStanding() != nil {
				p.standing = event.GetStanding()
			}
			outcome.Problems, outcome.Note = !event.GetOk(), event.GetLine()
			if !event.GetOk() {
				out.Line(event.GetLine(), tui.ToneBad)
			}
		})
		if outcome.Err == nil && !ended {
			outcome.Err = errors.New("NeMo Relay stopped answering before it said whether it worked.")
		}
		return outcome
	}, func() tea.Cmd { return p.load() })
}

// Turns NeMo Relay on or off, asking first: turning it on says what its plugins see and that its runtime is installed
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetOn()
	question := cards.Question{Text: "Stop running your NeMo Relay plugins on this profile's sessions?", Verb: "Turn off"}
	if on {
		question = cards.Question{Text: warning + " Turning it on installs its runtime first. Turn it on?", Verb: "Turn on"}
	}
	card.Confirm(question, func() tea.Cmd {
		title := "Turning NeMo Relay off"
		if on {
			title = "Turning NeMo Relay on"
		}
		return tea.Batch(p.steps(title, func() (stepping, error) {
			return p.service.Switch(p.kit.Env.Ctx, &nemorelayv1.SwitchRequest{Profile: p.profile, On: on})
		}), p.changed(on))
	})
	return nil
}

// Tells the screens that follow the switch of the profile in use that it changed, none for another profile
func (p *page) changed(on bool) tea.Cmd {
	if p.profile != "" {
		return nil
	}
	value := "false"
	if on {
		value = "true"
	}
	return p.kit.Changed(nemorelayconfig.Enabled, value)
}

// Opens the plugins file in the person's editor, then saves what they leave once NeMo Relay reads it without an error
func (p *page) edit() tea.Cmd {
	p.hub.Busy("Reading the plugins file...")
	return tui.Call(p.hub, func() (*nemorelayv1.PluginsResponse, error) {
		return p.service.Plugins(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	}, func(got *nemorelayv1.PluginsResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(""), tui.EditText(p.kit.Env.Ctx, "plugins.toml", got.GetText(), func(edited string, err error) tea.Cmd {
			switch {
			case errors.Is(err, tui.ErrNoEditor):
				return p.hub.Fail("No editor is set. Set EDITOR to the editor you use, or edit " + got.GetFile() + " directly.")
			case err != nil:
				return p.hub.Fail(tui.Reason(err))
			case edited == got.GetText():
				return p.hub.Done("The plugins file did not change.")
			}
			return p.save(edited)
		}))
	})
}

// Saves the plugins file once NeMo Relay reads it without an error, saying what it found
func (p *page) save(text string) tea.Cmd {
	p.hub.Busy("Saving the plugins file...")
	return tui.Call(p.hub, func() (*nemorelayv1.PluginsResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &nemorelayv1.SaveRequest{Profile: p.profile, Text: text})
	}, func(saved *nemorelayv1.PluginsResponse) tea.Cmd {
		if !saved.GetSaved() {
			p.said, p.saidWell = saved.GetFailure(), false
			return tea.Batch(p.hub.Fail("The plugins file was not saved."), p.load())
		}
		p.said, p.saidWell = "Saved the plugins file. The plugins run as it says from the next message on.", true
		for _, diagnostic := range saved.GetDiagnostics() {
			p.said += " " + strs.Capital(diagnostic.GetLevel()) + ": " + strs.Full(diagnostic.GetMessage())
		}
		return tea.Batch(p.hub.Done("Saved the plugins file."), p.load())
	})
}

// Keeps a plugin of the file off for the profile, or lets it run again
func (p *page) keep() tea.Cmd {
	var choices []tui.Choice
	for _, plugin := range p.standing.GetPlugins() {
		detail, verb := "Runs for this profile", "Keep off"
		if plugin.GetKeptOff() {
			detail, verb = "Kept off for this profile", "Run again"
		}
		choices = append(choices, tui.Choice{ID: plugin.GetName(), Title: plugin.GetName(), Detail: detail, Verb: verb})
	}
	if len(choices) == 0 {
		return p.hub.Fail("The plugins file sets up no plugin to keep off.")
	}
	return p.kit.Pick(p.hub, "Keep a plugin off", "Keep off", choices, "", func(choice tui.Choice) tea.Cmd {
		off := choice.Verb == "Keep off"
		return tui.Call(p.hub, func() (*nemorelayv1.StatusResponse, error) {
			return p.service.Keep(p.kit.Env.Ctx, &nemorelayv1.KeepRequest{Profile: p.profile, Kind: choice.ID, Off: off})
		}, func(kept *nemorelayv1.StatusResponse) tea.Cmd {
			p.standing = kept.GetStanding()
			if off {
				return p.hub.Done(choice.Title + " stays off. NeMo Relay starts again without it.")
			}
			return p.hub.Done(choice.Title + " runs again as the file sets it. NeMo Relay starts again with it.")
		})
	})
}

// Starts the runtime again
func (p *page) restart() tea.Cmd {
	p.hub.Busy("Starting NeMo Relay again...")
	return tui.Call(p.hub, func() (*nemorelayv1.StatusResponse, error) {
		return p.service.Restart(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	}, func(restarted *nemorelayv1.StatusResponse) tea.Cmd {
		p.standing = restarted.GetStanding()
		return p.hub.Done("NeMo Relay started again. " + restarted.GetStanding().GetPluginsSaid())
	})
}

// Installs the runtime again from its pins, on a job page that shows each step
func (p *page) reinstall() tea.Cmd {
	return p.steps("Installing NeMo Relay again", func() (stepping, error) {
		return p.service.Reinstall(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	})
}

// Shows the end of the runtime's log on a page of its own
func (p *page) log() tea.Cmd {
	return p.kit.Job(p.hub, "Log of NeMo Relay", func(out tui.Output) tui.Outcome {
		got, err := p.service.Log(p.kit.Env.Ctx, &nemorelayv1.LogRequest{Profile: p.profile, Lines: logged})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		out.Line(got.GetPath(), tui.ToneDim)
		if got.GetText() == "" {
			out.Line("The runtime wrote nothing to its log yet.", tui.ToneDim)
		}
		for _, line := range strings.Split(got.GetText(), "\n") {
			if line != "" {
				out.Line(line, tui.TonePlain)
			}
		}
		return tui.Outcome{Note: "The end of the log of NeMo Relay."}
	}, nil)
}

// Opens the settings of NeMo Relay for the profile of the page
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, nemorelayconfig.Key)))
}
