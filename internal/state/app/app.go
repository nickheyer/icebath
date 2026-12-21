// Package app provides the Server settings screen for managing local and remote server connections.
package app

import (
	"cmp"
	"context"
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
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the Server page.
const Screen = "server"

// ConnectionState exposes the client's active server attachment and local profile server routing.
type ConnectionState interface {
	Profile() string
	Running() string
	Local() bool
	Unreached() string
	LocalBackend() bool
	Backend(profile string) (string, error)
	SetBackend(profile, address string) error
	CheckSwitch(ctx context.Context, profile, backend string) (*harness.SwitchBlock, error)
}

type screens struct {
	state func() ConnectionState
}

// Register adds the Server screen to the terminal app.
func Register(host *app.App, st func() ConnectionState) {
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
			// Keep unknown profile names uncanonicalized so the page can report why they cannot be read
			if canon, err := profile.Canon(name); name != "" && err == nil {
				name = canon
			}
			var st ConnectionState
			if s.state != nil {
				st = s.state()
			}
			if st == nil {
				return (&page{kit: kit, settings: settings, profile: name, named: name,
					unreached: "The connection state of this window is unavailable."}).open()
			}
			named := cmp.Or(name, st.Profile())
			return (&page{kit: kit, state: st, settings: settings, profile: name, named: named, using: st.Running(),
				local: st.Local(), unreached: st.Unreached()}).open()
		},
	}}
}

type page struct {
	kit      *tui.Kit
	state    ConnectionState
	settings configv1connect.ConfigServiceClient
	// profile is the profile from the page argument (empty uses the active profile)
	profile string
	// named is the target profile for server changes on this page
	named   string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	// using is the connected server URL (empty for built-in), local marks this computer's server, and unreached is the startup error
	using, unreached string
	local            bool
	// saved is the configured server URL for new terminals on this profile
	saved  string
	loaded bool
	err    error
	rows   []row
}

// row represents an action row or a server config setting.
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
		// Intro shows the current terminal's server immediately; Status shows the saved setting once loaded to avoid row shifting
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
			case p.rows[i].setting != nil && p.state == nil:
				return "Server"
			case p.rows[i].setting != nil && p.using != "" && !p.local:
				// Settings belong to the remote server currently in use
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
	// Keep busy indicator visible until server state and config options finish loading
	busy := "Reading the server..."
	if p.named != "" {
		busy = "Reading the server for " + p.named + "..."
	}
	note := p.hub.Busy(busy)
	canEdit := p.state != nil && p.state.LocalBackend()
	reads := 1
	if canEdit {
		reads = 2
	} else {
		p.loaded = true
	}
	read := func() tea.Cmd {
		if reads--; reads == 0 {
			p.hub.Over(note)
		}
		return nil
	}
	if !canEdit {
		return tea.Batch(cmd, p.options.Load(read))
	}
	return tea.Batch(cmd, p.load(read), p.options.Load(read))
}

// load reads the saved server URL for the profile asynchronously.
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

// intro returns the banner text describing the server this terminal uses.
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	switch {
	case p.state == nil:
		return []string{render.Warm(p.unreached, t)}
	case p.unreached != "" && p.using == "":
		return []string{render.Warm(p.unreached+" Using icebath's built-in server until restart.", t)}
	case p.unreached != "" && p.local:
		return []string{render.Warm(p.unreached+" Using this computer's icebath server until restart.", t)}
	case p.using == "":
		return []string{"Using icebath's built-in server."}
	case p.local:
		return []string{"Connected to this computer's icebath server at " + backendAddress(p.using) + "."}
	}
	return []string{"Connected to server at " + backendAddress(p.using) + "."}
}

// status returns the footer text when the saved server differs from the current terminal's server.
func (p *page) status() string {
	current := p.using
	if p.local {
		current = ""
	}
	switch {
	case p.state == nil || !p.state.LocalBackend() || !p.loaded || p.err != nil:
		return ""
	case p.named != p.state.Profile():
		return p.named + " terminals use " + serverWords(p.saved)
	case p.saved != current:
		return "Next start uses " + serverWords(p.saved)
	}
	return ""
}

// serverWords formats a server description without credentials.
func serverWords(backend string) string {
	if backend == "" {
		return "icebath's built-in server"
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
	var rows []row
	if p.state != nil {
		if p.state.LocalBackend() {
			rows = append(rows, row{other: true})
			if p.saved != "" {
				rows = append(rows, row{own: true})
			}
		}
		if p.using == "" || p.local {
			rows = append(rows, row{copy: true})
		}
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
		return []string{"Use an icebath server on another computer for " + p.named + " to share sessions, settings, and keys.",
			render.Dim("Start it with icebath server on that machine, then enter its address and password from its Server page.", t)}
	case r.own:
		return []string{"Stop using " + backendAddress(p.saved) + " and switch back to the built-in server."}
	case r.copy:
		return []string{"Copy the connection URL and password for another machine to connect here.",
			render.Dim("Uses Public address when set, or this computer's network address while icebath server is running.", t)}
	}
	return p.options.Detail(r.setting)
}

// saving returns the status message shown after updating a profile's server.
func (p *page) saving(backend string) string {
	if p.named == p.state.Profile() {
		return "Connected to " + serverWords(backend) + ". Other terminals on " + p.named + " will switch on their next connection."
	}
	return "Terminals on " + p.named + " will use " + serverWords(backend) + " on their next connection."
}

// connect prompts for a remote server address and password and saves it for the profile.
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
			Help: "Server address or copied connection URL."},
		{ID: "password", Label: "Password", Kind: cards.FieldSecret, Value: password,
			Help: "Password from that computer's Server page, if not included in the URL."},
	}, "Use", func(values map[string]string) tea.Cmd {
		backend, err := backendURL(values["address"], values["password"])
		if err != nil {
			return p.hub.Fail(lang.Reason(err))
		}
		if u, _ := url.Parse(backend); u == nil || u.User == nil {
			return p.hub.Fail("Enter the server's password, or paste its full connection URL.")
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (struct{}, error) {
			// Switching the active profile's server moves this terminal, and active work may block the switch.
			if p.named == p.state.Profile() {
				block, err := p.state.CheckSwitch(p.kit.Env.Ctx, p.named, backend)
				if err != nil {
					return struct{}{}, err
				}
				if why := block.Summary("save the server"); why != "" {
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

// disconnect confirms and restores the profile to use the built-in server.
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

// copyAddress copies the local server's connection URL and password to the clipboard.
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
			return "", errors.New("The server has no password yet. A password is generated when the server starts.")
		}
		return connectAddress(public, listen, password)
	}, func(address string) tea.Cmd {
		return tea.Batch(clip.Copy(address), p.hub.Done("Copied connection address."))
	})
}

// connectAddress constructs a connection URL with credentials from the public or listen address.
func connectAddress(public, listen, password string) (string, error) {
	if public != "" {
		if !strings.Contains(public, "://") {
			public = "http://" + public
		}
		u, err := url.Parse(public)
		if err != nil || u.Host == "" {
			return "", errors.New("Invalid Public address. Set it to the server's https address.")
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
		return "", errors.New("The server only listens on " + host + ", so other computers cannot reach it. Set Address to 0.0.0.0:" + port +
			" or set Public address.")
	case host == "" || ip != nil && ip.IsUnspecified():
		reached := reachable()
		if reached == "" {
			return "", errors.New("No reachable network address found on this computer. Set Public address.")
		}
		host = reached
	}
	return (&url.URL{Scheme: "http", User: url.UserPassword("icebath", password), Host: net.JoinHostPort(host, port)}).String(), nil
}

// reachable returns a non-loopback global unicast address for this computer, IPv4 first.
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

// checkAddress validates a remote server address input.
func checkAddress(text string) string {
	if _, err := backendURL(text, "x"); err != nil {
		return "Enter a host, or an http or https URL."
	}
	return ""
}

// backendURL normalizes a server address and password into a full URL.
func backendURL(address, password string) (string, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("Invalid server address.")
	}
	if u.Port() == "" {
		u.Host += ":" + serverconfig.Port
	}
	// Preserve an embedded password unless overridden in the password field
	if kept, ok := u.User.Password(); password == "" && ok {
		password = kept
	}
	u.User = nil
	if password != "" {
		u.User = url.UserPassword("icebath", password)
	}
	return u.String(), nil
}
