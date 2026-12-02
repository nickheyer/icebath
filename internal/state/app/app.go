// Page of Server in the settings menu: which icebath server the windows of a profile run on, its own or one on another computer, and the
// address and password that other apps reach this computer's with
package app

import (
	"cmp"
	"errors"
	"net/url"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/internal/state"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of Server
const Screen = "server"

type screens struct {
	state *state.State
}

func Register(host *app.App, st *state.State) {
	host.Register(screens{state: st})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 40,
		Title: "Server",
		Short: "Use icebath on another computer, or let apps reach this one",
		Slash: []string{"server"},
		Usage: "[@profile]",
		Area:  serverconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			// A name of no profile is kept as typed, so the page says why it can't be read
			if canon, err := profile.Canon(name); name != "" && err == nil {
				name = canon
			}
			named := cmp.Or(name, s.state.Profile())
			return (&page{kit: kit, state: s.state, settings: settings, profile: name, named: named, using: s.state.Running(),
				unreached: s.state.Unreached()}).open()
		},
	}}
}

type page struct {
	kit      *tui.Kit
	state    *state.State
	settings configv1connect.ConfigServiceClient
	// Profile the page was opened with, empty for the one in use, whose settings its rows show
	profile string
	// Profile whose windows the page sets the server of: the one named, else the one this window is on
	named   string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	// Server this window runs on now, empty for its own, which changes only when it starts again, and why the one it was set to run on
	// could not be used as it started
	using, unreached string
	// Server the windows of the profile run on from their next start, read off the UI thread
	saved  string
	loaded bool
	err    error
	rows   []row
}

// Row of the page: using a server, the address apps reach this one with, or a setting of this server
type row struct {
	other, own, copy bool
	setting          *configv1.Setting
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Server",
		Glyph:   t.Glyphs.Server,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   p.intro,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch {
			case p.rows[i].setting != nil && p.using != "":
				// The settings of the server this window runs on, on its own computer
				return "Server at " + state.Address(p.using)
			case p.rows[i].setting != nil || p.rows[i].copy:
				return "This computer's server"
			}
			return "Windows of " + p.named
		},
		Detail: func(i int) []string { return p.detail(p.rows[i], p.list.Cut(i, 2)) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.setting != nil:
				return p.options.Hints(r.setting)
			case r.copy:
				return []wm.Hint{{Action: "hub.use", Label: "copy"}}
			case !p.loaded:
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "use"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.copy:
					return p.copyAddress()
				case r.setting != nil:
					return p.options.Change(r.setting)
				case !p.loaded:
					return nil
				case r.other:
					return p.connect()
				}
				return p.disconnect(l)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := p.rows[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	// The note says the page is being read until the server and the options both were, or until the options could not be, which says why
	// in its place
	p.hub.Busy("Reading the server of " + p.named + "…")
	reads := 2
	read := func() tea.Cmd {
		if reads--; reads == 0 && p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	}
	return tea.Batch(cmd, p.load(read), p.options.Load(read))
}

// Reads which server the windows of the profile run on from their next start, then runs then
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		saved, err := p.state.Backend(p.named)
		return func() tea.Cmd {
			p.saved, p.err, p.loaded = saved, err, true
			p.list.Refresh()
			return then()
		}
	})
}

// Which server this window runs on now, and which one the windows of the profile run on from their next start when that is another
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	var lines []string
	switch {
	case p.unreached != "" && p.using == "":
		lines = append(lines, render.Warm(p.unreached+" This window runs on icebath's own server until it starts again.", t))
	case p.using == "":
		lines = append(lines, "This window runs on icebath's own server.")
	default:
		lines = append(lines, "This window runs on the server at "+state.Address(p.using)+".")
	}
	switch {
	case p.err != nil:
		lines = append(lines, render.Bad(tui.Reason(p.err), t))
	case !p.loaded:
	case p.named != p.state.Profile() || p.saved != p.using:
		lines = append(lines, render.Warm("Windows of "+p.named+" started from now on run on "+serverWords(p.saved)+". Those open now keep theirs.", t))
	}
	return lines
}

// Server in words: icebath's own for none, else its address without the password
func serverWords(backend string) string {
	if backend == "" {
		return "icebath's own server"
	}
	return "the server at " + state.Address(backend)
}

func (p *page) order() []row {
	rows := []row{{other: true}}
	if p.saved != "" {
		rows = append(rows, row{own: true})
	}
	if p.using == "" {
		rows = append(rows, row{copy: true})
	}
	everyday, rare := p.options.Own(serverconfig.Key)
	for _, setting := range append(everyday, rare...) {
		rows = append(rows, row{setting: setting})
	}
	return rows
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.other:
		shown := ""
		switch {
		case !p.loaded:
			shown = render.Dim("Reading…", t)
		case p.saved != "":
			shown = render.Dim(state.Address(p.saved), t)
		}
		return []string{"Remote", "", shown}
	case r.own:
		return []string{"Local", "", ""}
	case r.copy:
		return []string{"Link", "", ""}
	}
	return p.options.Cells(r.setting)
}

func (p *page) detail(r row, cut bool) []string {
	t := p.kit.Env.Theme
	switch {
	case r.other:
		return []string{"Run the windows of " + p.named + " on the icebath server of another computer, which keeps the sessions, settings and keys.",
			render.Dim("Start it there with icebath server, then type the address and password its Server page shows.", t)}
	case r.own:
		return []string{"Stop using " + state.Address(p.saved) + " and run the windows of " + p.named + " on the server built into icebath again."}
	case r.copy:
		return []string{"Copy the address, with its password, that an app on another computer connects to this one with.",
			render.Dim("Others reach it while icebath server runs here, and only when the address below does not start with 127.", t)}
	}
	return p.options.Detail(r.setting, cut)
}

// What the page says once the server of the profile's windows is saved: from when it applies, and that the windows open now keep theirs
func (p *page) saving(backend string) string {
	return "Windows of " + p.named + " started from now on run on " + serverWords(backend) + ". Those open now keep theirs."
}

// Asks for the address and password of another server and keeps it for the profile's windows started from now on
func (p *page) connect() tea.Cmd {
	f := p.kit.Flow(p.hub, "Use another server")
	address, password := "", ""
	if u, err := url.Parse(p.saved); err == nil && p.saved != "" {
		if pass, ok := u.User.Password(); ok {
			password = pass
		}
		u.User = nil
		address = u.String()
	}
	return f.Ask("", []cards.Field{
		{ID: "address", Label: "Address", Value: address, Required: true, Check: checkAddress,
			Help: "Where the server is, such as 192.168.1.20, or the connect address copied on that computer."},
		{ID: "password", Label: "Password", Kind: cards.FieldSecret, Value: password,
			Help: "The password on the Server page of that computer, unless the address holds it."},
	}, "Use", func(values map[string]string) tea.Cmd {
		backend, err := backendURL(values["address"], values["password"])
		if err != nil {
			return p.hub.Fail(tui.Reason(err))
		}
		if u, _ := url.Parse(backend); u == nil || u.User == nil {
			return p.hub.Fail("Type the password of that server, or paste its connect address.")
		}
		p.hub.Busy("Saving…")
		return tui.Call(p.hub, func() (struct{}, error) {
			return struct{}{}, p.state.SetBackend(p.named, backend)
		}, func(struct{}) tea.Cmd {
			p.saved = backend
			p.list.Refresh()
			return tea.Batch(f.End(), p.hub.Done(p.saving(backend)))
		})
	})
}

// Has the profile's windows started from now on run on icebath's own server again
func (p *page) disconnect(l *cards.List) tea.Cmd {
	l.Confirm(cards.Question{Text: "Stop using " + state.Address(p.saved) + " for " + p.named + "?", Verb: "Stop"}, func() tea.Cmd {
		p.hub.Busy("Saving…")
		return tui.Call(p.hub, func() (struct{}, error) {
			return struct{}{}, p.state.SetBackend(p.named, "")
		}, func(struct{}) tea.Cmd {
			p.saved = ""
			p.list.Refresh()
			return p.hub.Done(p.saving(""))
		})
	})
	return nil
}

// Copies the address an app connects to this computer's server with, its password inside
func (p *page) copyAddress() tea.Cmd {
	p.hub.Busy("Reading the address…")
	return tui.Call(p.hub, func() ([2]string, error) {
		var out [2]string
		for i, key := range []string{serverconfig.Address, serverconfig.Token} {
			text, err := configapp.Raw(p.kit.Env.Ctx, p.settings, key, p.profile)
			if err != nil {
				return out, err
			}
			out[i] = text
		}
		return out, nil
	}, func(found [2]string) tea.Cmd {
		if found[1] == "" {
			return p.hub.Fail("The server has no password yet. icebath makes one the first time the server starts.")
		}
		return tea.Batch(clip.Copy((&url.URL{Scheme: "http", User: url.UserPassword("icebath", found[1]), Host: found[0]}).String()),
			p.hub.Done("Copied the connect address."))
	})
}

// Why the text is no address of a server, empty when it is one
func checkAddress(text string) string {
	if _, err := backendURL(text, "x"); err != nil {
		return "Type a host, such as 192.168.1.20, or an address such as http://192.168.1.20:" + serverconfig.Port + "."
	}
	return ""
}

// The address of a server with its password, http and the usual port filled in when the text leaves them out, no password when none is
// given
func backendURL(address, password string) (string, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("That is not the address of a server.")
	}
	if u.Port() == "" {
		u.Host += ":" + serverconfig.Port
	}
	// A connect address copied whole keeps the password it holds unless another is typed
	if kept, ok := u.User.Password(); password == "" && ok {
		password = kept
	}
	u.User = nil
	if password != "" {
		u.User = url.UserPassword("icebath", password)
	}
	return u.String(), nil
}
