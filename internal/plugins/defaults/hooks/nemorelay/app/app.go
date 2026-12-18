package app

import (
	"errors"
	"strings"
	"sync"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// NeMo Relay screen ID
const Screen = nemorelayconfig.Name

const pageContext = "nemorelay"

// refresh is the status polling interval; logged is the maximum log lines fetched.
const (
	refresh = 3 * time.Second
	logged  = 200
)

// warning is shown before enabling NeMo Relay and on the status page.
const warning = "NeMo Relay plugins can read and modify this profile's prompts, replies, and tool calls."

var pageKeys = []keys.Action{
	{ID: "nemorelay.switch", Context: pageContext, Label: "toggle", Doc: "Turn NeMo Relay on or off", Default: []string{"o"}},
	{ID: "nemorelay.edit", Context: pageContext, Label: "edit", Doc: "Edit this profile's plugin configuration", Default: []string{"e"}},
	{ID: "nemorelay.keep", Context: pageContext, Label: "disable", Doc: "Disable or enable a configured plugin", Default: []string{"k"}},
	{ID: "nemorelay.restart", Context: pageContext, Label: "restart", Doc: "Restart NeMo Relay", Default: []string{"r"}},
	{ID: "nemorelay.reinstall", Context: pageContext, Label: "reinstall", Doc: "Reinstall NeMo Relay", Default: []string{"i"}},
	{ID: "nemorelay.log", Context: pageContext, Label: "log", Doc: "Show recent runtime logs", Default: []string{"l"}},
	{ID: "nemorelay.settings", Context: pageContext, Label: "settings", Doc: "Open NeMo Relay settings", Default: []string{"s"}},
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
		Short:   "Manage NeMo Relay hooks",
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

// page renders NeMo Relay status for a single profile and polls for updates.
type page struct {
	kit     *tui.Kit
	service nemorelayv1connect.NemoRelayServiceClient
	// Target profile name, or empty to use the active profile.
	profile string
	hub     *cards.Hub
	card    *cards.Page
	// Latest fetched status and read error.
	standing *nemorelayv1.Standing
	err      error
	loaded   bool
	watching bool
}

func (p *page) open() tea.Cmd {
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
			turn := "enable"
			if p.standing.GetOn() {
				turn = "disable"
			}
			return []wm.Hint{{Action: "nemorelay.switch", Label: turn}, {Action: "nemorelay.edit", Label: "edit"},
				{Action: "nemorelay.keep", Label: "disable"}, {Action: "nemorelay.restart", Label: "restart"}, {Action: "nemorelay.log", Label: "log"},
				{Action: "nemorelay.settings", Label: "settings"}}
		},
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	p.hub.Busy("Loading NeMo Relay status...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// Runtime phase labels, built on first use.
var phases = sync.OnceValue(func() map[string]string {
	return map[string]string{"stopped": "Starts with the next message", "installing": "Installing", "starting": "Starting",
		"running": "Running", "waiting": "Waiting to restart", "broken": "Failed to start"}
})

// lines builds the NeMo Relay screen content blocks for width w.
func (p *page) lines(w int) []string {
	t := p.kit.Env.Theme
	switch {
	case !p.loaded:
		return nil
	case p.standing == nil:
		return []string{render.Dim(tui.Waiting(p.loaded, p.err, ""), t)}
	}
	s := p.standing
	var lines []string
	switch {
	case !s.GetOn():
		lines = append(lines, render.Dim(t.Glyphs.Hollow+" Off", t))
	case s.GetPhase() == "running" && (s.GetPluginsState() == "failed" || s.GetPluginsState() == "foreign"):
		lines = append(lines, render.Warm(t.Glyphs.Warn+" Running, but plugins are inactive", t))
	case s.GetPhase() == "running":
		lines = append(lines, render.Good(t.Glyphs.Live+" On", t))
	case s.GetPhase() == "broken":
		lines = append(lines, render.Bad(t.Glyphs.Fail+" Enabled, but the runtime cannot start", t))
	default:
		lines = append(lines, render.Warm(t.Glyphs.Warn+" On, "+strings.ToLower(phases()[s.GetPhase()]), t))
	}
	why, said := "", ""
	if s.GetPhase() != "running" {
		why = s.GetWhy()
	}
	if s.GetOn() {
		said = s.GetPluginsSaid()
	}
	runtime := render.Facts([]render.Fact{{Label: "Runtime", Value: phases()[s.GetPhase()]},
		{Label: "Why", Value: why}, {Label: "Installed", Value: installed()[s.GetInstalled()]}, {Label: "Plugins file", Value: s.GetPluginsFile()},
		{Label: "Read from", Value: strings.Join(s.GetConfigPaths(), ", ")}, {Label: "Plugins", Value: said}}, w, t)
	var plugins []render.Fact
	for _, plugin := range s.GetPlugins() {
		{
			var state string
			switch plugin.GetState() {
			case "loaded":
				state = render.Good("loaded", t)
			case "kept_off":
				state = render.Dim("disabled here", t)
			case "refused":
				state = render.Bad("loaded despite being disabled, so NeMo Relay is inactive", t)
			case "failed":
				state = render.Bad("failed: "+plugin.GetFailure(), t)
			case "not_selected":
				state = render.Dim("not selected", t)
			default:
				state = render.Dim("disabled in config", t)
			}
			name := plugin.GetName()
			if plugin.GetDynamic() {
				name += " (" + plugin.GetKind() + ")"
			}
			plugins = append(plugins, render.Fact{Label: name, Value: state})
		}
	}
	var restart []string
	if s.GetRestartNeeded() {
		restart = []string{render.Warm(t.Glyphs.Warn+" The plugins file or disabled plugins changed since NeMo Relay started. Restart it "+
			"to apply changes.", t)}
	}
	var counts []string
	if c := s.GetCounts(); c != nil && c.GetStarts() > 0 {
		// Counters reflect activity since icebath started.
		counts = render.Facts([]render.Fact{{Label: "Tool calls", Value: strs.Number(float64(c.GetTools()))},
			{Label: "Model requests", Value: strs.Number(float64(c.GetModels() + c.GetStreams()))},
			{Label: "Refusals", Value: strs.Number(float64(c.GetRefusals()))}, {Label: "Bypassed calls", Value: strs.Number(float64(c.GetFallbacks()))},
			{Label: "Exits", Value: strs.Number(float64(c.GetExits()))}}, w, t)
	}
	var seen []render.Fact
	if events := s.GetEvents(); len(events) > 0 {
		for _, event := range events[max(0, len(events)-8):] {
			seen = append(seen, render.Fact{Label: event.GetKind(), Value: strs.Filled(event.GetName(), event.GetCategory())})
		}
	}
	var wrong []render.Fact
	if failures := s.GetFailures(); len(failures) > 0 {
		for _, failure := range failures[max(0, len(failures)-5):] {
			at := ""
			if failure.GetAt() != nil {
				at = strs.Relative(failure.GetAt().AsTime())
			}
			wrong = append(wrong, render.Fact{Label: at, Value: render.Warm(failure.GetWhat(), t)})
		}
	}
	return render.Blocks(lines, []string{warning}, runtime, render.Facts(plugins, w, t), counts,
		render.Section("Plugin events", render.Facts(seen, w, t), t), render.Section("Recent failures", render.Facts(wrong, w, t), t), restart)
}

// Labels for the runtime's Python install state, built on first use.
var installed = sync.OnceValue(func() map[string]string {
	return map[string]string{"absent": "No (installs when enabled)", "current": "Yes (pinned version)", "outdated": "Yes (outdated pins)",
		"broken": "Yes (broken)", "unsupported": "Unsupported on this platform"}
})

// load fetches NeMo Relay status and shows an error toast only on initial or newly failing reads.
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
		return func() tea.Cmd {
			if !p.loaded {
				p.hub.Quiet()
			}
			told := err != nil && p.err == nil
			p.loaded, p.err = true, err
			if err == nil {
				p.standing = got.GetStanding()
			}
			if told {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// watch starts periodic status polling while the page remains visible.
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting():
			return p.tick()
		}
		return tea.Batch(p.load(), p.tick())
	})
}

// stepping abstracts the Switch and Reinstall server streams.
type stepping interface {
	Receive() (*nemorelayv1.SwitchEvent, error)
	Close() error
}

// steps displays streaming progress on a job page. The server operation continues if closed.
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
			if standing := event.GetStanding(); standing != nil {
				p.kit.Apply(func() tea.Cmd {
					p.standing = standing
					cards.Stir()
					return nil
				})
			}
			outcome.Problems, outcome.Note = !event.GetOk(), event.GetLine()
			if !event.GetOk() {
				out.Line(event.GetLine(), tui.ToneBad)
			}
		})
		if outcome.Err == nil && !ended {
			outcome.Err = errors.New("NeMo Relay stream ended without a completion status.")
		}
		return outcome
	}, func() tea.Cmd { return p.load() })
}

// toggle prompts for confirmation and enables or disables NeMo Relay.
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetOn()
	question := cards.Question{Text: "Stop running your NeMo Relay plugins on this profile's sessions?", Verb: "Disable"}
	if on {
		question = cards.Question{Text: warning + " Turning it on installs its runtime first. Turn it on?", Verb: "Enable"}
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

// changed notifies dependent screens when NeMo Relay is toggled for the active profile.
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

// edit opens plugins.toml in the user's editor and saves validated changes.
func (p *page) edit() tea.Cmd {
	p.hub.Busy("Loading plugins file...")
	return tui.Call(p.hub, func() (*nemorelayv1.PluginsResponse, error) {
		return p.service.Plugins(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	}, func(got *nemorelayv1.PluginsResponse) tea.Cmd {
		p.hub.Quiet()
		return tea.Batch(tui.EditText(p.kit.Env.Ctx, "plugins.toml", got.GetText(), func(edited string, err error) tea.Cmd {
			switch {
			case errors.Is(err, tui.ErrNoEditor):
				return p.hub.Fail("No editor configured. Set EDITOR or edit " + got.GetFile() + " directly.")
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			case edited == got.GetText():
				return p.hub.Done("No changes to plugins file.")
			}
			return p.save(edited)
		}))
	})
}

// save validates and persists edited plugins.toml content.
func (p *page) save(text string) tea.Cmd {
	p.hub.Busy("Saving plugins file...")
	return tui.Call(p.hub, func() (*nemorelayv1.PluginsResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &nemorelayv1.SaveRequest{Profile: p.profile, Text: text})
	}, func(saved *nemorelayv1.PluginsResponse) tea.Cmd {
		if !saved.GetSaved() {
			return tea.Batch(p.hub.Fail(strings.TrimSpace("Failed to save plugins file. "+strs.Full(saved.GetFailure()))), p.load())
		}
		said := "Saved plugins file. Changes take effect on the next message."
		for _, diagnostic := range saved.GetDiagnostics() {
			said += " " + strs.Capital(diagnostic.GetLevel()) + ": " + strs.Full(diagnostic.GetMessage())
		}
		return tea.Batch(p.hub.Done(said), p.load())
	})
}

// keep toggles per-profile plugin exclusions.
func (p *page) keep() tea.Cmd {
	var choices []tui.Choice
	for _, plugin := range p.standing.GetPlugins() {
		detail, verb := "Enabled for this profile", "Disable"
		if plugin.GetKeptOff() {
			detail, verb = "Disabled for this profile", "Enable"
		}
		choices = append(choices, tui.Choice{ID: plugin.GetName(), Title: plugin.GetName(), Detail: detail, Verb: verb})
	}
	if len(choices) == 0 {
		return p.hub.Fail("No plugins are configured in the plugins file.")
	}
	return p.kit.Pick(p.hub, "Disable plugin", "Disable", choices, "", func(choice tui.Choice) tea.Cmd {
		off := choice.Verb == "Disable"
		return tui.Call(p.hub, func() (*nemorelayv1.StatusResponse, error) {
			return p.service.Keep(p.kit.Env.Ctx, &nemorelayv1.KeepRequest{Profile: p.profile, Kind: choice.ID, Off: off})
		}, func(kept *nemorelayv1.StatusResponse) tea.Cmd {
			p.standing = kept.GetStanding()
			if off {
				return p.hub.Done(choice.Title + " disabled. NeMo Relay will restart without it.")
			}
			return p.hub.Done(choice.Title + " enabled. NeMo Relay is restarting with it.")
		})
	})
}

// restart restarts the NeMo Relay runtime.
func (p *page) restart() tea.Cmd {
	p.hub.Busy("Restarting NeMo Relay...")
	return tui.Call(p.hub, func() (*nemorelayv1.StatusResponse, error) {
		return p.service.Restart(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	}, func(restarted *nemorelayv1.StatusResponse) tea.Cmd {
		p.standing = restarted.GetStanding()
		return p.hub.Done("NeMo Relay restarted. " + restarted.GetStanding().GetPluginsSaid())
	})
}

// reinstall reinstalls the NeMo Relay Python runtime from pinned dependencies.
func (p *page) reinstall() tea.Cmd {
	return p.steps("Reinstalling NeMo Relay", func() (stepping, error) {
		return p.service.Reinstall(p.kit.Env.Ctx, &nemorelayv1.ProfileRequest{Profile: p.profile})
	})
}

// log displays recent NeMo Relay runtime logs.
func (p *page) log() tea.Cmd {
	return p.kit.Job(p.hub, "NeMo Relay log", func(out tui.Output) tui.Outcome {
		got, err := p.service.Log(p.kit.Env.Ctx, &nemorelayv1.LogRequest{Profile: p.profile, Lines: logged})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		out.Line(got.GetPath(), tui.ToneDim)
		if got.GetText() == "" {
			out.Line("No runtime logs yet.", tui.ToneDim)
		}
		for _, line := range strings.Split(got.GetText(), "\n") {
			if line != "" {
				out.Line(line, tui.TonePlain)
			}
		}
		return tui.Outcome{Note: "Recent NeMo Relay logs."}
	}, nil)
}

// settings opens NeMo Relay configuration for the current profile.
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, nemorelayconfig.Key)))
}
