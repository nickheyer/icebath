// Package app provides the key proxy UI screen opened from Sandbox.
package app

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	egressv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// tokensContext is the keymap context for stand-in tokens.
const tokensContext = "proxy.tokens"

var actions = []keys.Action{
	{ID: "proxy.reveal", Context: tokensContext, Label: "show", Doc: "Toggle full display of stand-in tokens", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := egressv1connect.NewEgressServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSafety,
		Order:   30,
		Title:   "Key proxy",
		Short:   "Keep your API keys out of Docker sandboxes",
		Slash:   []string{"proxy"},
		Usage:   "[@profile]",
		Actions: actions,
		Where:   map[string]string{tokensContext: "Key proxy stand-in tokens"},
		Pickers: map[string]tui.Picker{ironconfig.Proxy: {
			Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
				return (&page{kit: kit, hub: hub, service: service, settings: settings, profile: ask.Profile}).open()
			},
			Beside: func(key string) []string {
				if key == ironconfig.Enabled {
					return ironconfig.Options
				}
				return nil
			},
			Shown: func(ask tui.Ask) string { return switchShown(ask.Values[ironconfig.Enabled]) },
		}},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return kit.Open(sandboxScreen, profile.Join(name, ironconfig.Key))
		},
	}}
}

// switchValue caches a parsed boolean config value.
type switchValue struct {
	value string
	on    bool
}

// lastSwitch caches the most recent switch value for Sandbox screen repaints.
var lastSwitch atomic.Pointer[switchValue]

// switchShown returns On, Off, or the verbatim ${NAME} variable reference for a switch value.
func switchShown(value string) string {
	var written string
	if yaml.Unmarshal([]byte(value), &written) == nil && config.Referencing(written) {
		return strings.TrimSpace(written)
	}
	return strs.OnOff(hidden(value))
}

// hidden reports whether the switch value enables key hiding.
func hidden(value string) bool {
	if last := lastSwitch.Load(); last != nil && last.value == value {
		return last.on
	}
	var on bool
	yaml.Unmarshal([]byte(value), &on)
	lastSwitch.Store(&switchValue{value: value, on: on})
	return on
}

// Screen is the key proxy screen ID.
const Screen = "proxy"

// sandboxScreen is the Sandbox screen ID.
const sandboxScreen = "sandbox"

// page manages the key proxy UI state for a profile.
type page struct {
	kit      *tui.Kit
	hub      *cards.Hub
	service  egressv1connect.EgressServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	list     *cards.List
	options  *configapp.Rows
	status   *egressv1.StatusResponse
	loaded   bool
	err      error
	// asked tracks issued status requests, and taken tracks the latest applied response.
	asked, taken int
	// stays leaves the proxy stopped after setup completes.
	stays bool
}

// row represents one row in the key proxy list.
type row struct {
	hide, start, again, rotate   bool
	starts, tokens               bool
	stop, restart, reload, rules bool
	setting                      *configv1.Setting
	advanced                     bool
	cells                        []string
}

func (p *page) open() tea.Cmd {
	var shown []row
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Key proxy",
		Glyph:   p.kit.Env.Theme.Glyphs.Settings,
		Key:     "proxy",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil || shown[i].advanced {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.hide && p.on():
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			case r.hide:
				return []wm.Hint{{Action: "hub.use", Label: "enable"}}
			case r.start:
				return []wm.Hint{{Action: "hub.use", Label: "start"}}
			case r.stop:
				return []wm.Hint{{Action: "hub.use", Label: "stop"}}
			case r.restart:
				return []wm.Hint{{Action: "hub.use", Label: "restart"}}
			case r.reload:
				return []wm.Hint{{Action: "hub.use", Label: "reload"}}
			case r.rules:
				return []wm.Hint{{Action: "hub.use", Label: "copy"}}
			case r.again, r.rotate:
				return []wm.Hint{{Action: "hub.use", Label: "set up"}}
			case r.starts && p.stays:
				return []wm.Hint{{Action: "hub.use", Label: "enable"}}
			case r.starts:
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			case r.tokens, r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.hide && p.on():
					return p.off()
				case r.hide:
					return p.turn(&egressv1.TurnRequest{On: true, Stopped: p.stays}, "Setting up")
				case r.start:
					return p.start()
				case r.stop:
					return p.stop()
				case r.restart:
					return p.restart()
				case r.reload:
					return p.reload()
				case r.rules:
					return tea.Batch(clip.Copy(p.status.GetConfig()), p.hub.Done("Copied rules file path."))
				case r.again:
					return p.turn(&egressv1.TurnRequest{On: true, Again: true, Stopped: p.stays}, "Setup")
				case r.rotate:
					return p.turn(&egressv1.TurnRequest{On: true, Again: true, Rotate: true, Stopped: p.stays}, "Rotate")
				case r.starts:
					p.stays = !p.stays
					p.list.Refresh()
					return nil
				case r.tokens:
					return p.tokens()
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				_, open, _ := p.options.OwnCoveredAdvanced(ironconfig.Key, ironconfig.Enabled)
				return open()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading key proxy status...")
				return p.load(p.quiet)
			},
		},
	})
	p.list.ToggleDetail()
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(p.hub.Push(p.list), p.load(nil))
}

// on reports whether key hiding is enabled.
func (p *page) on() bool { return p.status.GetEnabled() }

// running reports whether the proxy is running and listening.
func (p *page) running() bool { return p.status.GetPid() != 0 && p.status.GetListening() }

// configured reports whether proxy settings, CA certificate, and tokens exist.
func (p *page) configured() bool {
	return p.status.GetConfig() != "" && p.status.GetAuthority() != "" && len(p.status.GetMappings()) > 0
}

func (p *page) rows() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	rows := []row{{hide: true}}
	if p.on() && p.configured() && !p.running() {
		rows = append(rows, row{start: true})
	}
	if p.running() {
		rows = append(rows, row{restart: true}, row{reload: true}, row{stop: true})
	}
	if p.status.GetConfig() != "" {
		rows = append(rows, row{rules: true})
	}
	if len(p.status.GetMappings()) > 0 {
		rows = append(rows, row{tokens: true})
	}
	if p.on() {
		rows = append(rows, row{again: true}, row{rotate: true})
	}
	rows = append(rows, row{starts: true})
	// Sandbox renders options inline beside the switch, so show them as rows here.
	everyday, rare := p.options.OwnCovered(ironconfig.Key, ironconfig.Enabled)
	advanced, _, apart := p.options.OwnCoveredAdvanced(ironconfig.Key, ironconfig.Enabled)
	if !apart {
		everyday = append(everyday, rare...)
	}
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	if apart {
		rows = append(rows, row{advanced: true, cells: advanced})
	}
	return rows
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.hide:
		return []string{"Hide", "", strs.OnOff(p.on())}
	case r.start:
		return []string{"Start", "", ""}
	case r.stop:
		return []string{"Stop", "", ""}
	case r.restart:
		return []string{"Restart", "", ""}
	case r.reload:
		return []string{"Reload", "", ""}
	case r.rules:
		return []string{"Rules", "", p.status.GetConfig()}
	case r.again:
		return []string{"Setup", "", ""}
	case r.rotate:
		return []string{"Rotate", "", ""}
	case r.starts:
		return []string{"Autostart", "", strs.OnOff(!p.stays)}
	case r.tokens:
		return []string{"Tokens", opens, strs.Count(len(p.status.GetMappings()), "provider")}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return r.cells
}

// detail returns help lines for the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.hide && p.on() && p.running():
		return []string{fmt.Sprintf("Docker sandboxes reach providers through the proxy (PID %d, port %d), which injects your real keys on outbound requests.",
			p.status.GetPid(), p.status.GetPort()), render.Dim("Disabling this stops the proxy.", t)}
	case r.hide && p.on():
		return []string{"Docker sandboxes reach providers through the proxy, which injects your real keys on outbound requests.",
			render.Dim("Disabling this stops the proxy.", t)}
	case r.hide:
		return []string{"Route Docker sandbox traffic through a local proxy that injects API keys on outbound requests so sandboxes never contain them.",
			render.Dim("Enabling opens a setup progress view.", t)}
	case r.start:
		return []string{"Start the proxy with its saved configuration so Docker sandboxes can launch."}
	case r.stop:
		return []string{"Stop the proxy while keeping key hiding enabled.", render.Dim("Docker sandboxes cannot launch until the proxy is running again.", t)}
	case r.restart:
		return []string{"Restart the proxy to pick up updated API keys."}
	case r.reload:
		return []string{"Reload proxy rules without dropping active connections.", render.Dim("Use after editing the rules file.", t)}
	case r.rules:
		return []string{"Proxy rules file (editable manually)."}
	case r.again:
		return []string{"Create tokens for newly added providers and rewrite proxy settings.",
			render.Dim("Existing tokens are preserved so running sandboxes keep working.", t)}
	case r.rotate:
		return []string{"Generate new stand-in tokens for all providers and rewrite proxy settings.",
			render.Dim("Running sandboxes use old tokens and must be restarted.", t)}
	case r.starts:
		return []string{"Start the proxy automatically after setup completes.", render.Dim("When disabled, the proxy stays stopped after setup.", t)}
	case r.tokens:
		return []string{"Stand-in tokens and target hosts for each provider key.",
			render.Dim("Tokens are masked until revealed.", t)}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

// load refreshes proxy status and options, then runs after if non-nil.
func (p *page) load(after func() tea.Cmd) tea.Cmd {
	return tea.Batch(p.readState(after), p.options.Load(nil))
}

// readState fetches proxy status, refreshes the list, and runs after while ignoring stale responses.
func (p *page) readState(after func() tea.Cmd) tea.Cmd {
	p.asked++
	asked := p.asked
	return tui.Async(func() func() tea.Cmd {
		status, err := p.service.Status(p.kit.Env.Ctx, &egressv1.StatusRequest{Profile: p.profile})
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if asked > p.taken {
				p.taken = asked
				p.loaded, p.err = true, err
				if err == nil {
					p.status = status
				}
				p.list.Refresh()
				if err != nil {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
			}
			if after != nil {
				cmds = append(cmds, after())
			}
			return tea.Batch(cmds...)
		}
	})
}

// quiet clears the busy message if the page is still waiting.
func (p *page) quiet() tea.Cmd {
	if p.hub.Waiting() {
		p.hub.Quiet()
	}
	return nil
}

// off disables key hiding and stops the proxy.
func (p *page) off() tea.Cmd {
	p.hub.Busy("Turning off...")
	return tui.Async(func() func() tea.Cmd {
		done, outcome := p.receive(&egressv1.TurnRequest{Profile: p.profile}, nil)
		return func() tea.Cmd { return p.ended(done, outcome) }
	})
}

// ended refreshes the page after disabling key hiding and notifies listeners.
func (p *page) ended(done *egressv1.TurnDone, outcome tui.Outcome) tea.Cmd {
	switch {
	case outcome.Err != nil && p.kit.Env.Ctx.Err() != nil:
		return nil
	case outcome.Err != nil:
		return p.load(func() tea.Cmd { return p.hub.Fail(lang.Reason(outcome.Err)) })
	case !done.GetOk():
		return p.load(func() tea.Cmd { return p.hub.Fail(done.GetNote()) })
	}
	return tea.Batch(p.load(func() tea.Cmd { return p.hub.Done(done.GetNote()) }), p.changed(done))
}

// changed notifies other screens when the active profile's switch state changes.
func (p *page) changed(done *egressv1.TurnDone) tea.Cmd {
	if p.profile != "" || !done.GetOk() {
		return nil
	}
	return p.kit.Changed(ironconfig.Enabled, strconv.FormatBool(done.GetOn()))
}

// tones maps turn line tones to job view tones, built on first use.
var tones = sync.OnceValue(func() map[egressv1.Tone]tui.Tone {
	return map[egressv1.Tone]tui.Tone{egressv1.Tone_TONE_STEP: tui.ToneStep, egressv1.Tone_TONE_GOOD: tui.ToneGood,
		egressv1.Tone_TONE_WARN: tui.ToneWarn, egressv1.Tone_TONE_BAD: tui.ToneBad, egressv1.Tone_TONE_DIM: tui.ToneDim}
})

// receive streams a turn operation to completion, writing events to out when non-nil.
func (p *page) receive(request *egressv1.TurnRequest, out tui.Output) (*egressv1.TurnDone, tui.Outcome) {
	request.Profile = p.profile
	stream, err := p.service.Turn(p.kit.Env.Ctx, request)
	if err != nil {
		return nil, tui.Outcome{Err: err}
	}
	defer stream.Close()
	var done *egressv1.TurnDone
	outcome := tui.Stream(stream.Receive, func(event *egressv1.TurnEvent, outcome *tui.Outcome) {
		switch kind := event.GetKind().(type) {
		case *egressv1.TurnEvent_Done:
			done = kind.Done
			outcome.Problems, outcome.Note = !done.GetOk(), done.GetNote()
		case *egressv1.TurnEvent_Line:
			if out != nil {
				out.Line(kind.Line.GetText(), tones()[kind.Line.GetTone()])
			}
		case *egressv1.TurnEvent_Minted:
			if out != nil {
				minted(out, kind.Minted)
			}
		}
	})
	if outcome.Err == nil && done == nil {
		outcome.Err = errors.New("Key proxy closed the stream before reporting an outcome.")
	}
	return done, outcome
}

// turn runs a proxy setup or disable operation in a background job view.
func (p *page) turn(request *egressv1.TurnRequest, title string) tea.Cmd {
	var done *egressv1.TurnDone
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		var outcome tui.Outcome
		done, outcome = p.receive(request, out)
		return outcome
	}, func() tea.Cmd { return tea.Batch(p.load(nil), p.changed(done)) })
}

// minted logs generated stand-in tokens and uncovered provider keys.
func minted(out tui.Output, minted *egressv1.Minted) {
	for _, m := range minted.GetMappings() {
		out.Line("Stand-in token for "+m.GetEnv()+".", tui.TonePlain)
	}
	if uncovered := minted.GetUncovered(); len(uncovered) > 0 {
		out.Line("The proxy cannot cover "+strs.And(uncovered)+". Those real keys remain inside the sandbox.", tui.ToneWarn)
	}
}

// tokens opens a list of stand-in tokens and their target hosts.
func (p *page) tokens() tea.Cmd {
	mappings := p.status.GetMappings()
	full := false
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Tokens",
		Glyph:   p.kit.Env.Theme.Glyphs.Keys,
		Key:     "proxy:tokens",
		Context: tokensContext,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Columns: []render.Column{{Title: "Variable"}, {Title: "Sites", Flex: 1}, {Title: "Token"}},
		Rows: func() [][]string {
			theme := p.kit.Env.Theme
			rows := make([][]string, len(mappings))
			for i, m := range mappings {
				token := m.GetToken()
				if !full {
					token = redact.Ends(token)
				}
				rows[i] = []string{m.GetEnv(), render.Dim(strings.Join(m.GetHosts(), ", "), theme), token}
			}
			return rows
		},
		Hints: func(*cards.List, int) []wm.Hint {
			reveal := "show"
			if full {
				reveal = "hide"
			}
			return []wm.Hint{{Action: "hub.use", Label: "copy"}, {Action: "proxy.reveal", Label: reveal}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(mappings) {
					return nil
				}
				return tea.Batch(clip.Copy(mappings[i].GetToken()), p.hub.Done("Copied token for "+mappings[i].GetEnv()+"."))
			},
			"proxy.reveal": func(l *cards.List, _ int) tea.Cmd {
				full = !full
				l.Refresh()
				return nil
			},
		},
	})
	return p.hub.Push(list)
}

// start starts the proxy and displays any refusal reason.
func (p *page) start() tea.Cmd {
	p.hub.Busy("Starting the proxy...")
	return tui.Call(p.hub, func() (*egressv1.StartResponse, error) {
		return p.service.Start(p.kit.Env.Ctx, &egressv1.StartRequest{Profile: p.profile})
	}, func(started *egressv1.StartResponse) tea.Cmd {
		if refusal := started.GetRefusal(); refusal != "" {
			return p.readState(func() tea.Cmd { return p.hub.Fail("Failed to start proxy. " + refusal + " " + started.GetHint()) })
		}
		return p.readState(func() tea.Cmd {
			return p.hub.Done(fmt.Sprintf("Proxy running (PID %d, port %d).", started.GetPid(), started.GetPort()))
		})
	})
}

// stop stops the proxy while keeping key hiding enabled.
func (p *page) stop() tea.Cmd {
	p.hub.Busy("Stopping the proxy...")
	return tui.Call(p.hub, func() (*egressv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &egressv1.StopRequest{Profile: p.profile})
	}, func(*egressv1.StopResponse) tea.Cmd {
		return p.readState(func() tea.Cmd { return p.hub.Done("Proxy stopped.") })
	})
}

// restart stops and starts the proxy.
func (p *page) restart() tea.Cmd {
	p.hub.Busy("Restarting the proxy...")
	return tui.Call(p.hub, func() (*egressv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &egressv1.StopRequest{Profile: p.profile})
	}, func(*egressv1.StopResponse) tea.Cmd { return p.start() })
}

// reload instructs the running proxy to reload its rules.
func (p *page) reload() tea.Cmd {
	p.hub.Busy("Reloading the rules...")
	return tui.Call(p.hub, func() (*egressv1.ReloadResponse, error) {
		return p.service.Reload(p.kit.Env.Ctx, &egressv1.ReloadRequest{Profile: p.profile})
	}, func(*egressv1.ReloadResponse) tea.Cmd {
		return p.readState(func() tea.Cmd { return p.hub.Done("Proxy rules reloaded.") })
	})
}
