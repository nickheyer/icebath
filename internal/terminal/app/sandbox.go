package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the Sandbox page.
const Screen = "sandbox"

// firstOptions and lastOptions define the display order for Sandbox settings.
var (
	firstOptions = []string{terminalconfig.Cwd, terminalconfig.HomeMode, terminalconfig.ContainerPersistent, terminalconfig.SudoPassword,
		terminalconfig.Notifications}
	lastOptions = []string{terminalconfig.EnvPassthrough}
)

func sandboxScreen(service terminalv1connect.BackendServiceClient, settings configv1connect.ConfigServiceClient,
	sudo terminalv1connect.SudoServiceClient) tui.Screen {
	return tui.Screen{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   50,
		Title:   "Sandbox",
		Short:   "Choose and configure the command environment",
		Slash:   []string{"sandbox"},
		Aliases: []string{"backends"},
		Usage:   "[@profile] [place]",
		Area:    terminalconfig.Key,
		Pages:   func(kit *tui.Kit, name string) []tui.Page { return sandboxPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			p := &sandbox{kit: kit, service: service, settings: settings, profile: name}
			return p.open(strings.ToLower(strings.TrimSpace(target)))
		},
		// Listen for sudo password prompts from app startup (sudo.go).
		Start: func(kit *tui.Kit) tea.Cmd { return listenSudo(kit, sudo) },
	}
}

// sandbox stores state for the Sandbox settings screen and its child pages.
type sandbox struct {
	kit      *tui.Kit
	service  terminalv1connect.BackendServiceClient
	settings configv1connect.ConfigServiceClient
	// Target profile name (empty uses the active profile).
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	// Backends from the last load.
	places []*terminalv1.Backend
	loaded bool
	err    error
	// Request counters to ignore stale backend responses, and the active busy note ID.
	asked, taken, reading int
	note                  int
	// True if a child page was opened so the root list reloads on return.
	opened bool
}

// sandboxRow represents a row on the Sandbox root list.
type sandboxRow struct {
	place    *terminalv1.Backend
	setting  *configv1.Setting
	opens    bool
	advanced bool
	cells    []string
}

// open displays the Sandbox root list and navigates to target once backends load.
func (p *sandbox) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []sandboxRow
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Sandbox",
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.rows()
			cells := make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = p.cells(row)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].place != nil {
				return "Places"
			}
			return "Options"
		},
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		// Reload when returning from a child page (e.g., key proxy) that may change status.
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.opened || p.hub.Depth() > 0 {
				return nil
			}
			p.opened = false
			return p.load(nil)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return p.hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.place != nil && row.place.GetReady() && !row.place.GetSelected():
					return p.use(row.place)
				case row.place != nil:
					return p.placePage(row.place.GetName())
				case row.setting != nil:
					p.opened = row.opens
					return p.options.Change(row.setting)
				}
				if _, _, open := p.sandboxOptions(); open != nil {
					p.opened = true
					return open()
				}
				return nil
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if place := shown[i].place; place != nil {
					return p.placePage(place.GetName())
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.load(nil) },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.reach(target) }))
}

// rows builds the row list for the Sandbox root view.
func (p *sandbox) rows() []sandboxRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []sandboxRow
	for _, place := range p.places {
		rows = append(rows, sandboxRow{place: place})
	}
	shown, advanced, _ := p.sandboxOptions()
	for _, setting := range shown {
		rows = append(rows, sandboxRow{setting: setting, opens: setting.GetPicks() != ""})
	}
	if advanced != nil {
		rows = append(rows, sandboxRow{advanced: true, cells: advanced})
	}
	return rows
}

// sandboxOptions returns Sandbox settings sorted in setup order, plus an optional advanced row.
func (p *sandbox) sandboxOptions() (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	everyday, rare := p.options.Section(terminalconfig.Key)
	advanced, open, apart := p.options.Advanced(terminalconfig.Key)
	if !apart {
		everyday = append(everyday, rare...)
	}
	rank := func(setting *configv1.Setting) int {
		switch key := setting.GetKey(); {
		case setting.GetPicks() != "":
			return 3
		case slices.Contains(firstOptions, key):
			return 0
		case slices.Contains(lastOptions, key):
			return 2
		}
		return 1
	}
	ordered := slices.Clone(everyday)
	slices.SortStableFunc(ordered, func(a, b *configv1.Setting) int {
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra - rb
		}
		if rank(a) == 0 {
			return slices.Index(firstOptions, a.GetKey()) - slices.Index(firstOptions, b.GetKey())
		}
		return 0
	})
	return ordered, advanced, open
}

func (p *sandbox) cells(row sandboxRow) []string {
	t := p.kit.Env.Theme
	switch {
	case row.place != nil:
		return []string{row.place.GetTitle(), p.kit.Mark(true, row.place.GetSelected()), stateWords(row.place, t)}
	case row.opens:
		return []string{row.setting.GetTitle(), render.Dim(t.Glyphs.Forward, t), p.options.Cells(row.setting)[2]}
	case row.setting != nil:
		return p.options.Cells(row.setting)
	}
	return row.cells
}

// stateWords formats the backend status string with tone coloring.
func stateWords(place *terminalv1.Backend, t theme.Theme) string {
	switch {
	case place.GetReady():
		return render.Good(place.GetState(), t)
	case place.GetMissing():
		return render.Bad(place.GetState(), t)
	}
	return render.Warm(place.GetState(), t)
}

// detail returns the detail lines for a Sandbox row.
func (p *sandbox) detail(row sandboxRow) []string {
	switch {
	case row.place != nil:
		var why []string
		if reason := row.place.GetWhy(); reason != "" {
			why = []string{render.Warm(strs.Full(reason), p.kit.Env.Theme)}
		}
		return render.Blocks([]string{strs.Full(row.place.GetAbout())}, why)
	case row.opens:
		var help []string
		if text := row.setting.GetHelp(); text != "" {
			help = []string{render.Dim(text, p.kit.Env.Theme)}
		}
		return render.Blocks([]string{row.setting.GetDescription()}, help)
	case row.setting != nil:
		return p.options.Detail(row.setting)
	}
	return nil
}

func (p *sandbox) hints(row sandboxRow) []wm.Hint {
	switch {
	case row.place != nil && row.place.GetReady() && !row.place.GetSelected():
		return []wm.Hint{{Action: "hub.use", Label: "use"}, {Action: "hub.edit", Label: "open"}}
	case row.place != nil, row.opens, row.advanced:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	}
	return p.options.Hints(row.setting)
}

// reach opens the backend or sub-page matching target by name, title, or section.
func (p *sandbox) reach(target string) tea.Cmd {
	if target == "" {
		return nil
	}
	for i, row := range p.rows() {
		switch {
		case row.place != nil && (row.place.GetName() == target || strings.EqualFold(row.place.GetTitle(), target)):
			p.root.Select(i)
			return p.placePage(row.place.GetName())
		case row.opens && (row.setting.GetSection() == target || strings.EqualFold(row.setting.GetTitle(), target)):
			p.root.Select(i)
			p.opened = true
			return p.options.Change(row.setting)
		}
	}
	return p.hub.Say("Unknown command environment "+target+".", cards.NoteInfo)
}

// folder returns the active window working directory for folder-linked backends such as Vercel.
func (p *sandbox) folder() string {
	if p.kit.Env.WorkDir == nil {
		return ""
	}
	return p.kit.Env.WorkDir()
}

// load refreshes backends and options, then runs then.
func (p *sandbox) load(then func() tea.Cmd) tea.Cmd {
	return p.read(nil, then)
}

// read fetches backends and options asynchronously, showing a busy indicator and running said and then.
func (p *sandbox) read(said, then func() tea.Cmd) tea.Cmd {
	folder := p.folder()
	p.asked++
	asked := p.asked
	p.reading++
	if p.loaded && p.note == 0 && !p.hub.Waiting() {
		p.note = p.hub.Busy("Checking command environments...")
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Backends(p.kit.Env.Ctx, &terminalv1.BackendsRequest{Profile: p.profile, Folder: folder})
		return func() tea.Cmd {
			p.reading--
			if p.reading == 0 && p.note != 0 {
				// Only dismiss the busy note if another operation has not replaced it.
				p.hub.Over(p.note)
				p.note = 0
			}
			// Ignore out-of-order backend responses while still refreshing options.
			var failed tea.Cmd
			if asked > p.taken {
				p.taken = asked
				// Show a toast on new load errors or when reporting an action result.
				if err != nil && (p.err == nil || lang.Reason(err) != lang.Reason(p.err) || said != nil) {
					failed = p.hub.Fail(lang.Reason(err))
				}
				p.loaded, p.err = true, err
				if err == nil {
					p.places = response.GetBackends()
				}
				p.refresh()
			}
			var told tea.Cmd
			if said != nil {
				told = said()
			}
			return tea.Batch(failed, told, p.options.Load(func() tea.Cmd {
				p.refresh()
				if then == nil || err != nil {
					return nil
				}
				return then()
			}))
		}
	})
}

// busy displays a busy note, replacing any pending load note.
func (p *sandbox) busy(text string) {
	p.note = 0
	p.hub.Busy(text)
}

// refresh redraws all watched lists.
func (p *sandbox) refresh() {
	p.views.Refresh()
}

// watch registers a list to refresh on backend/option updates.
func (p *sandbox) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// find returns the backend matching name from the latest load, or nil.
func (p *sandbox) find(name string) *terminalv1.Backend {
	for _, place := range p.places {
		if place.GetName() == name {
			return place
		}
	}
	return nil
}

// use switches the active command backend and displays the server's status note.
func (p *sandbox) use(place *terminalv1.Backend) tea.Cmd {
	p.busy("Saving...")
	folder := p.folder()
	return tui.Call(p.hub, func() (*terminalv1.UseResponse, error) {
		return p.service.Use(p.kit.Env.Ctx, &terminalv1.UseRequest{Profile: p.profile, Backend: place.GetName(), Folder: folder})
	}, func(response *terminalv1.UseResponse) tea.Cmd {
		var changed tea.Cmd
		if p.profile == "" {
			changed = p.kit.Changed(terminalconfig.Backend, strconv.Quote(place.GetName()))
		}
		said := func() tea.Cmd {
			if response.GetHeld() {
				return p.hub.Say(response.GetNote(), cards.NoteInfo)
			}
			return p.hub.Done(response.GetNote())
		}
		// Keep the spinner active while reloading backends so the note updates alongside the list.
		return tea.Batch(changed, p.read(said, nil))
	})
}
