// Package app implements the Relay management page.
package app

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/app/known"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	relayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/relay/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/relay/v1/relayv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page group headings
const (
	clientsGroup = "Clients"
	optionsGroup = "Options"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := relayv1connect.NewRelayServiceClient(conn)
	settings, providers := configv1connect.NewConfigServiceClient(conn), providerv1connect.NewProviderServiceClient(conn)
	return []tui.Screen{{
		ID:    relayconfig.Name,
		Group: tui.GroupModels,
		Order: 80,
		Title: "Relay",
		Short: "Expose your providers to other apps through icebath",
		Slash: []string{relayconfig.Name},
		Usage: "[@profile]",
		Area:  relayconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, providers: providers, profile: name}).open()
		},
	}}
}

type page struct {
	kit      *tui.Kit
	service  relayv1connect.RelayServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	status   *relayv1.StatusResponse
	loaded   bool
	err      error
	rows     []row
	// Request sequence numbers for discarding stale async status responses.
	asked, heard int
	// providers lists the profile's providers for a new client.
	providers providerv1connect.ProviderServiceClient
}

// row represents an item on the Relay page.
type row struct {
	turn     *configv1.Setting
	client   *relayv1.Client
	add      bool
	models   bool
	setting  *configv1.Setting
	advanced bool
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Relay",
		Glyph:   t.Glyphs.Server,
		Key:     relayconfig.Name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// Display provider terms in the intro while showing the relay address in the status trailer.
		Intro:   func() []string { return []string{render.Dim(relayconfig.Notice, p.kit.Env.Theme)} },
		Status:  p.trailer,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			p.rows, advanced = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r, advanced)
			}
			return cells
		},
		Group:  func(i int) string { return p.group(p.rows[i]) },
		Detail: func(i int) []string { return p.detail(p.rows[i]) },
		Facts: func(i int) []render.Fact {
			return p.options.Facts(cmp.Or(p.rows[i].turn, p.rows[i].setting))
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return p.use(l, p.rows[i]) },
			"hub.add": func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.client != nil:
					return p.remove(l, r.client)
				case r.setting != nil:
					return p.options.Reset(l, r.setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading relay status...")
				return tea.Batch(p.read(func() tea.Cmd {
					p.hub.Quiet()
					return nil
				}), p.options.Load(nil))
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(relayconfig.Name, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.options.Load(nil), p.read(nil))
}

// trailer returns the listening URL when the relay is active.
func (p *page) trailer() string {
	if s := p.status; s.GetEnabled() && s.GetListening() {
		return "Listening at http://" + s.GetAddress() + "/v1"
	}
	return ""
}

// read refreshes the relay status and runs then on completion.
func (p *page) read(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		status, err := p.service.Status(p.kit.Env.Ctx, &relayv1.StatusRequest{Profile: p.profile})
		return func() tea.Cmd {
			var failed tea.Cmd
			if at > p.heard {
				p.heard = at
				if err != nil && (p.err == nil || then != nil) {
					failed = p.hub.Fail(lang.Reason(err))
				}
				p.err, p.loaded = err, true
				if err == nil {
					p.status = status
				}
				p.list.Refresh()
			}
			if then != nil {
				return tea.Batch(failed, then())
			}
			return failed
		}
	})
}

func (p *page) order() ([]row, []string) {
	if p.status == nil {
		return nil, nil
	}
	var rows []row
	if setting := p.options.Setting(relayconfig.Enabled); setting != nil {
		rows = append(rows, row{turn: setting})
	}
	for _, client := range p.status.GetClients() {
		rows = append(rows, row{client: client})
	}
	rows = append(rows, row{add: true}, row{models: true})
	everyday, _ := p.options.Section(relayconfig.Key)
	for _, setting := range everyday {
		if setting.GetKey() != relayconfig.Enabled {
			rows = append(rows, row{setting: setting})
		}
	}
	advanced, _, ok := p.options.Advanced(relayconfig.Key)
	if ok {
		rows = append(rows, row{advanced: true})
	}
	return rows, advanced
}

func (p *page) group(r row) string {
	switch {
	case r.client != nil, r.add:
		return clientsGroup
	case r.setting != nil, r.advanced, r.models:
		return optionsGroup
	}
	return ""
}

// used formats a client's request count and estimated cost.
func used(client *relayv1.Client) string {
	said := strs.Count(int(client.GetRequests()), "request")
	if cost := client.GetCost(); cost > 0 {
		said += fmt.Sprintf(", $%.2f", cost)
	}
	return said
}

func (p *page) cells(r row, advanced []string) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.turn != nil:
		return p.options.Cells(r.turn)
	case r.client != nil:
		return []string{r.client.GetName(), "", used(r.client)}
	case r.add:
		return []string{"Add", opens, ""}
	case r.models:
		return []string{"Models offered", opens, ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return advanced
}

func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.turn != nil:
		return p.options.Detail(r.turn)
	case r.client != nil:
		c := r.client
		lines := []string{fmt.Sprintf("%s in (%s cached), %s out (%s reasoning).",
			strs.Count(int(c.GetInput()+c.GetCacheRead()), "token"), strs.Count(int(c.GetCacheRead()), "token"),
			strs.Count(int(c.GetOutput()), "token"), strs.Count(int(c.GetReasoning()), "token"))}
		reach := "Accesses all relay providers"
		if len(c.GetProviders()) > 0 {
			reach = "Accesses " + strs.And(c.GetProviders())
		}
		if c.GetLimit() > 0 {
			reach += fmt.Sprintf(", limited to %d requests/min", c.GetLimit())
		}
		lines = append(lines, reach+".")
		if refused := c.GetRefused(); refused > 0 {
			lines = append(lines, render.Warm(strs.Count(int(refused), "request")+" rejected. See the relay log for details.", t))
		}
		if last := c.GetLast(); last != nil {
			lines = append(lines, render.Dim("Last active "+last.AsTime().Local().Format("Jan 2 15:04")+".", t))
		}
		return lines
	case r.add:
		return []string{"Generate an API key for an external application. Shown once and copied to clipboard.", render.Dim("Configure the application with base URL http://"+
			p.status.GetAddress()+"/v1, this API key, and models formatted as provider/model.", t)}
	case r.models:
		return []string{"Models available through the relay, formatted as provider/model."}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

func (p *page) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add}
	}
	switch r := p.rows[i]; {
	case r.turn != nil:
		return append(p.options.Hints(r.turn), add)
	case r.client != nil:
		return []wm.Hint{{Action: "hub.use", Label: "renew key"}, {Action: "hub.remove", Label: "remove"}, add}
	case r.add:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case r.setting != nil:
		return append(p.options.Hints(r.setting), add)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.turn != nil && p.status.GetEnabled():
		return p.options.Change(r.turn)
	case r.turn != nil:
		// Confirm provider terms before enabling the relay.
		l.Confirm(cards.Question{Text: "Enable relay? " + relayconfig.Notice, Verb: "Enable"}, func() tea.Cmd {
			return tea.Batch(p.options.Change(r.turn), p.read(nil))
		})
		return nil
	case r.client != nil:
		return p.renew(l, r.client)
	case r.add:
		return p.add()
	case r.models:
		return p.models()
	case r.setting != nil:
		return p.options.Change(r.setting)
	}
	_, open, _ := p.options.Advanced(relayconfig.Key)
	return open()
}

// add prompts for a new client name, loads available providers, and creates the client.
func (p *page) add() tea.Cmd {
	return p.kit.Ask(p.hub, "New client", cards.Field{Label: "Name"}, "Next", func(name string) tea.Cmd {
		p.hub.Busy("Loading providers...")
		return tui.Async(func() func() tea.Cmd {
			choices := known.Providers(p.kit.Env.Ctx, p.providers, p.profile)
			return func() tea.Cmd {
				p.hub.Quiet()
				return p.reach(name, choices)
			}
		})
	})
}

// reach prompts for allowed providers and per-minute rate limit, then creates the client.
func (p *page) reach(name string, choices []cards.Choice) tea.Cmd {
	field := cards.Field{Label: "Providers", Kind: cards.FieldList, Choices: choices, Adding: "Add a provider",
		Help: "Leave blank to allow all providers."}
	return p.kit.AskAny(p.hub, name+" providers", field, "Next", func(named string) tea.Cmd {
		providers := cards.ItemsOf(named)
		limit := cards.Field{Label: "Requests per minute", Help: "Leave blank or 0 for unlimited.", Check: func(text string) string {
			if n, err := strconv.Atoi(strings.TrimSpace(strs.Filled(text, "0"))); err != nil || n < 0 {
				return "must be a non-negative integer"
			}
			return ""
		}}
		return p.kit.AskAny(p.hub, name+" limit", limit, "Generate", func(limit string) tea.Cmd {
			// Validation already ensured a valid non-negative integer.
			n, _ := strconv.Atoi(strings.TrimSpace(strs.Filled(limit, "0")))
			p.hub.Busy("Generating key...")
			return tui.Call(p.hub, func() (*relayv1.KeyResponse, error) {
				return p.service.AddClient(p.kit.Env.Ctx, &relayv1.AddClientRequest{Profile: p.profile, Name: name, Providers: providers,
					Limit: int32(n)})
			}, func(made *relayv1.KeyResponse) tea.Cmd {
				return tea.Batch(clip.Copy(made.GetKey()), p.hub.PopTo(p.list), p.read(func() tea.Cmd {
					return p.hub.Done("Copied key for " + name + " (shown once): " + made.GetKey())
				}))
			})
		})
	})
}

// renew confirms and rotates a client's API key.
func (p *page) renew(l *cards.List, client *relayv1.Client) tea.Cmd {
	l.Confirm(cards.Question{Text: "Generate a new key for " + client.GetName() + "? Its current key stops working immediately.", Verb: "Renew"}, func() tea.Cmd {
		p.hub.Busy("Generating key...")
		return tui.Call(p.hub, func() (*relayv1.KeyResponse, error) {
			return p.service.RenewClient(p.kit.Env.Ctx, &relayv1.ClientRequest{Profile: p.profile, Name: client.GetName()})
		}, func(made *relayv1.KeyResponse) tea.Cmd {
			return tea.Batch(clip.Copy(made.GetKey()), p.read(func() tea.Cmd {
				return p.hub.Done("Copied new key for " + client.GetName() + " (shown once): " + made.GetKey())
			}))
		})
	})
	return nil
}

// remove confirms and deletes a relay client.
func (p *page) remove(l *cards.List, client *relayv1.Client) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove " + client.GetName() + "? Its key stops working immediately.", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + client.GetName() + "...")
		return tui.Call(p.hub, func() (*relayv1.RemoveClientResponse, error) {
			return p.service.RemoveClient(p.kit.Env.Ctx, &relayv1.ClientRequest{Profile: p.profile, Name: client.GetName()})
		}, func(*relayv1.RemoveClientResponse) tea.Cmd {
			return p.read(func() tea.Cmd { return p.hub.Done("Removed " + client.GetName() + ".") })
		})
	})
	return nil
}

// models pushes a list of relay model IDs that can be copied to the clipboard.
func (p *page) models() tea.Cmd {
	p.hub.Busy("Loading models...")
	return tui.Call(p.hub, func() (*relayv1.ModelsResponse, error) {
		return p.service.Models(p.kit.Env.Ctx, &relayv1.ModelsRequest{Profile: p.profile})
	}, func(listed *relayv1.ModelsResponse) tea.Cmd {
		p.hub.Quiet()
		models := listed.GetModels()
		list := cards.NewList(p.kit.Env, cards.ListSpec{
			Title:   "Models offered",
			Glyph:   p.kit.Env.Theme.Glyphs.Models,
			Key:     relayconfig.Name + ":models",
			Context: cards.HubContext,
			Primary: "hub.use",
			Intro:   func() []string { return []string{"Model IDs accepted in requests through the relay."} },
			Columns: []render.Column{{Title: "Model", Flex: 1}},
			Rows: func() [][]string {
				rows := make([][]string, len(models))
				for i, model := range models {
					rows[i] = []string{model}
				}
				return rows
			},
			Empty: func() string { return "No models yet." },
			Hints: func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: "copy"}} },
			Actions: map[string]func(*cards.List, int) tea.Cmd{
				"hub.use": func(_ *cards.List, i int) tea.Cmd {
					if i < 0 || i >= len(models) {
						return nil
					}
					return tea.Batch(clip.Copy(models[i]), p.hub.Done("Copied "+models[i]+"."))
				},
			},
		})
		return p.hub.Push(list)
	})
}
