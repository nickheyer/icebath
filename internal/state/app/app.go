// Package app draws the Server page in the settings menu: the icebath server that the terminals on a profile use, the built-in server or a
// server on another computer, and the address and password that other apps use to reach the server on this computer.
package app

import (
	"cmp"
	"errors"
	"net"
	"net/url"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the Server page.
const Screen = "server"

// ConnectionState exposes the client's active server attachment and profile server settings.
type ConnectionState interface {
	Profile() string
	Running() string
	Unreached() string
	Backend(profile string) (string, error)
	SetBackend(profile, address string) error
}

type screens struct {
	state ConnectionState
}

// Register adds the Server screen to the terminal app.
func Register(host *app.App, st ConnectionState) {
	host.Register(screens{state: st})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 40,
		Title: "Server",
		Short: "Manage local and remote server connections",
		Slash: []string{"server"},
		Usage: "[@profile]",
		Area:  serverconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			// An unknown profile name stays as typed, so the page can explain why it cannot read that profile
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
	state    ConnectionState
	settings configv1connect.ConfigServiceClient
	// profile is the profile from the page argument. It is empty when the page shows the profile in use. The page rows show the settings
	// for this profile.
	profile string
	// named is the profile that receives the server choice on this page: the profile from the argument, otherwise the profile that this
	// terminal uses
	named   string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	// using is the server that this terminal uses, or empty when it uses the built-in server. unreached explains why this terminal could
	// not reach its configured server at start.
	using, unreached string
	// saved is the server that new terminals on the profile use. load reads it off the UI thread.
	saved  string
	loaded bool
	err    error
	rows   []row
}

// row is one page row: use another server, go back to the built-in server, copy the connect address for this server, or a server setting.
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
		// The intro shows the server that this terminal uses, which is known when the page opens. The frame trailer shows the server for
		// new terminals after load reads it, so no row moves when that read finishes.
		Intro:   p.intro,
		Status:  p.status,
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
				// These settings belong to the server that this terminal uses, on that server computer
				return "Server at " + backendAddress(p.using)
			case p.rows[i].setting != nil || p.rows[i].copy:
				return "This computer's server"
			}
			return p.named + " terminals"
		},
		Detail: func(i int) []string { return p.detail(p.rows[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(p.rows[i].setting) },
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
	// A busy note shows until both the server and the options are read, whether or not the reads work
	note := p.hub.Busy("Reading the server for " + p.named + "...")
	reads := 2
	read := func() tea.Cmd {
		if reads--; reads == 0 {
			p.hub.Over(note)
		}
		return nil
	}
	return tea.Batch(cmd, p.load(read), p.options.Load(read))
}

// load reads the server that new terminals on the profile use, then runs then.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		saved, err := p.state.Backend(p.named)
		return func() tea.Cmd {
			p.saved, p.err, p.loaded = saved, err, true
			p.list.Refresh()
			if err != nil {
				return tea.Batch(p.hub.Fail(lang.Reason(err)), then())
			}
			return then()
		}
	})
}

// intro returns the line over the rows: the server that this terminal uses, which is known when the page opens.
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	switch {
	case p.unreached != "" && p.using == "":
		return []string{render.Warm(p.unreached+" This terminal uses icebath's own server until it starts again.", t)}
	case p.using == "":
		return []string{"This terminal uses icebath's own server."}
	}
	return []string{"This terminal uses the server at " + backendAddress(p.using) + "."}
}

// status returns the frame's trailer: the server that the profile's new terminals use, when it differs from this terminal's server.
func (p *page) status() string {
	switch {
	case !p.loaded || p.err != nil:
		return ""
	case p.named != p.state.Profile():
		return p.named + " terminals use " + serverWords(p.saved)
	case p.saved != p.using:
		return "Next start uses " + serverWords(p.saved)
	}
	return ""
}

// serverWords describes a server in words: icebath's own server when backend is empty, otherwise its address without the password.
func serverWords(backend string) string {
	if backend == "" {
		return "icebath's own server"
	}
	return "the server at " + backendAddress(backend)
}

func backendAddress(backend string) string {
	u, err := url.Parse(backend)
	if err != nil {
		return "that address"
	}
	u.User = nil
	return u.Redacted()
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
			shown = render.Dim("Reading...", t)
		case p.saved != "":
			shown = render.Dim(backendAddress(p.saved), t)
		}
		return []string{"Remote", "", shown}
	case r.own:
		return []string{"Local", "", ""}
	case r.copy:
		return []string{"Link", "", ""}
	}
	return p.options.Cells(r.setting)
}

func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.other:
		return []string{"Use an icebath server on another computer for " + p.named + ". That server stores the sessions, settings and keys.",
			render.Dim("Start it there with icebath server, then type the address and password from its Server page.", t)}
	case r.own:
		return []string{"Stop using " + backendAddress(p.saved) + " and go back to the server built into icebath."}
	case r.copy:
		return []string{"Copy the address and password another computer uses to connect to this one.",
			render.Dim("It uses Public address when set, otherwise this computer's network address. Others reach it while icebath server runs here.", t)}
	}
	return p.options.Detail(r.setting)
}

// saving returns the note after the profile server is saved: this terminal connects to it at once when the terminal is on the profile,
// and other terminals follow on their next connection.
func (p *page) saving(backend string) string {
	if p.named == p.state.Profile() {
		return "This terminal connects to " + serverWords(backend) + " now. Other terminals on " + p.named + " follow when they next connect."
	}
	return "Terminals on " + p.named + " use " + serverWords(backend) + " when they next connect."
}

// connect asks for the address and password for another server and saves that server for new terminals on the profile.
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
			Help: "Where the server is, or the connect address copied on that computer."},
		{ID: "password", Label: "Password", Kind: cards.FieldSecret, Value: password,
			Help: "The password from that computer's Server page, unless the address includes it."},
	}, "Use", func(values map[string]string) tea.Cmd {
		backend, err := backendURL(values["address"], values["password"])
		if err != nil {
			return p.hub.Fail(lang.Reason(err))
		}
		if u, _ := url.Parse(backend); u == nil || u.User == nil {
			return p.hub.Fail("Type that server's password, or paste its connect address.")
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (struct{}, error) {
			// Saving a server for the profile on this window moves the terminal there, and active work on its current server can refuse
			// that move
			if p.named == p.state.Profile() {
				if why := p.kit.Refuses(p.named, backend, "save the server"); why != "" {
					return struct{}{}, errors.New(why)
				}
			}
			return struct{}{}, p.state.SetBackend(p.named, backend)
		}, func(struct{}) tea.Cmd {
			p.saved = backend
			p.list.Refresh()
			return tea.Batch(f.End(), p.hub.Done(p.saving(backend)))
		})
	})
}

// disconnect asks the user to confirm, then makes new terminals on the profile use icebath's own server again.
func (p *page) disconnect(l *cards.List) tea.Cmd {
	l.Confirm(cards.Question{Text: "Stop using " + backendAddress(p.saved) + " for " + p.named + "?", Verb: "Stop"}, func() tea.Cmd {
		p.hub.Busy("Saving...")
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

// copyAddress copies the connect address for the server on this computer, with its password inside. It uses Public address when set,
// otherwise the listen address, with this computer's network address in place of an address that listens everywhere. A server that
// listens on loopback only gets an error, because no other computer can reach it.
func (p *page) copyAddress() tea.Cmd {
	p.hub.Busy("Reading the address...")
	return tui.Call(p.hub, func() (string, error) {
		var found [3]string
		for i, key := range []string{serverconfig.PublicURL, serverconfig.Address, serverconfig.Token} {
			text, err := configapp.Raw(p.kit.Env.Ctx, p.settings, key, p.profile)
			if err != nil {
				return "", err
			}
			found[i] = strings.TrimSpace(text)
		}
		public, listen, password := found[0], found[1], found[2]
		if password == "" {
			return "", errors.New("The server has no password yet. icebath makes one the first time the server starts.")
		}
		return connectAddress(public, listen, password)
	}, func(address string) tea.Cmd {
		return tea.Batch(clip.Copy(address), p.hub.Done("Copied the connect address."))
	})
}

// connectAddress builds the connect address for the server on this computer, with its password, from the public address when set,
// otherwise from the listen address. The error explains why no other computer can reach the server.
func connectAddress(public, listen, password string) (string, error) {
	if public != "" {
		if !strings.Contains(public, "://") {
			public = "http://" + public
		}
		u, err := url.Parse(public)
		if err != nil || u.Host == "" {
			return "", errors.New("Public address is not an address. Set it to the server's https address.")
		}
		u.User = url.UserPassword("icebath", password)
		return u.String(), nil
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = listen, serverconfig.Port
	}
	ip := net.ParseIP(host)
	switch {
	case host == "localhost" || ip != nil && ip.IsLoopback():
		return "", errors.New("The server listens on " + host + " only, so no other computer reaches it. Set Address to 0.0.0.0:" + port +
			" or set Public address.")
	case host == "" || ip != nil && ip.IsUnspecified():
		reached := reachable()
		if reached == "" {
			return "", errors.New("This computer has no network address another computer could reach. Set Public address.")
		}
		host = reached
	}
	return (&url.URL{Scheme: "http", User: url.UserPassword("icebath", password), Host: net.JoinHostPort(host, port)}).String(), nil
}

// reachable returns a network address for this computer, IPv4 first, or an empty string when the computer has no such address.
func reachable() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var six string
	for _, addr := range addrs {
		prefix, ok := addr.(*net.IPNet)
		if !ok || prefix.IP.IsLoopback() || prefix.IP.IsLinkLocalUnicast() || !prefix.IP.IsGlobalUnicast() {
			continue
		}
		if prefix.IP.To4() != nil {
			return prefix.IP.String()
		}
		if six == "" {
			six = prefix.IP.String()
		}
	}
	return six
}

// checkAddress explains why the text is not a server address, or returns an empty string when the text is a valid address.
func checkAddress(text string) string {
	if _, err := backendURL(text, "x"); err != nil {
		return "Type a host, or an http or https address."
	}
	return ""
}

// backendURL builds a server address with its password. It fills in http and the usual port when the text leaves them out. When neither
// the text nor the password field has a password, the address has no password.
func backendURL(address, password string) (string, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("That is not a server address.")
	}
	if u.Port() == "" {
		u.Host += ":" + serverconfig.Port
	}
	// A full connect address keeps its embedded password unless the user types a different password
	if kept, ok := u.User.Password(); password == "" && ok {
		password = kept
	}
	u.User = nil
	if password != "" {
		u.User = url.UserPassword("icebath", password)
	}
	return u.String(), nil
}
