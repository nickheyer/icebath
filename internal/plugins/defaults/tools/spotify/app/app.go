package app

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	spotifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Spotify screen ID
const Screen = "spotify"

const spotifyContext = "spotify"

// Refresh interval for playback state while the screen is visible
const refresh = 5 * time.Second

var spotifyKeys = []keys.Action{
	{ID: "spotify.toggle", Context: spotifyContext, Label: "play/pause", Doc: "Play or pause Spotify playback", Default: []string{"p"}},
	{ID: "spotify.next", Context: spotifyContext, Label: "next", Doc: "Skip to the next track", Default: []string{"f"}},
	{ID: "spotify.previous", Context: spotifyContext, Label: "previous", Doc: "Go back to the previous track", Default: []string{"b"}},
	{ID: "spotify.louder", Context: spotifyContext, Label: "louder", Doc: "Increase volume by 10%", Default: []string{"]"}},
	{ID: "spotify.quieter", Context: spotifyContext, Label: "quieter", Doc: "Decrease volume by 10%", Default: []string{"["}},
	{ID: "spotify.shuffle", Context: spotifyContext, Label: "shuffle", Doc: "Toggle shuffle", Default: []string{"s"}},
	{ID: "spotify.repeat", Context: spotifyContext, Label: "repeat", Doc: "Cycle repeat mode (off, context, track)",
		Default: []string{"r"}},
	{ID: "spotify.signin.open", Context: signinContext, Label: "open", Doc: "Open the sign-in link in your local browser",
		Default: []string{"o"}},
	{ID: "spotify.signin.copy", Context: signinContext, Label: "copy", Doc: "Copy the sign-in link", Default: []string{"c"}},
	{ID: "spotify.signin.paste", Context: signinContext, Label: "paste", Doc: "Paste the final redirect URL from your browser",
		Default: []string{"p"}},
}

type screens struct{}

func Register(registry *app.Registry, tools *toolsapp.Registry) {
	registry.Register(screens{})
	tools.Register(views{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := spotifyv1connect.NewSpotifyServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   64,
		Title:   "Spotify",
		Short:   "Connect Spotify and control playback",
		Slash:   []string{"spotify"},
		Usage:   "[@profile] [signin|play|pause|next|previous|volume|devices|search ...]",
		Actions: spotifyKeys,
		Where:   map[string]string{spotifyContext: "Spotify", signinContext: "Spotify sign in"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// List row kinds
const (
	rowAccount = iota
	rowPlaying
	rowVolume
	rowShuffle
	rowRepeat
	rowDevice
	rowSetting
	rowAdvanced
)

type row struct {
	kind    int
	device  *spotifyv1.Device
	setting *configv1.Setting
}

// Spotify screen state for a single profile
type page struct {
	kit      *tui.Kit
	service  spotifyv1connect.SpotifyServiceClient
	settings configv1connect.ConfigServiceClient
	// Selected profile name. Empty uses the active profile
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *spotifyv1.StatusResponse
	player  *spotifyv1.PlayerResponse
	devices []*spotifyv1.Device
	// Playback fetch error message, or empty on success
	problem string
	loaded  bool
	err     error
	rows    []row
	// Row cells and opener callback for the advanced settings entry
	advanced []string
	opening  func() tea.Cmd
	watching bool
	// Monotonic request counters to discard stale responses
	asked, heard int
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Spotify",
		Glyph:   t.Glyphs.Live,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{spotifyContext},
		Primary: "hub.use",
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
			switch p.rows[i].kind {
			case rowAccount:
				return "Account"
			case rowPlaying, rowVolume, rowShuffle, rowRepeat:
				return "Playing"
			case rowDevice:
				return "Devices"
			}
			return "Settings"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			if p.rows[i].kind == rowAccount && p.signed() {
				return []render.Fact{{Label: "Permissions", Value: strings.Join(p.status.GetScopes(), ", ")}}
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Empty:   func() string { return tui.Waiting(p.loaded, p.err, "") },
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free: map[string]bool{"hub.refresh": true, "spotify.toggle": true, "spotify.next": true, "spotify.previous": true, "spotify.louder": true,
			"spotify.quieter": true, "spotify.shuffle": true, "spotify.repeat": true},
		Hints:   p.hints,
		Actions: p.actions(),
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	p.hub.Busy("Loading Spotify...")
	cmds := []tea.Cmd{cmd, p.options.Load(nil), p.load(), p.watch()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// Reports whether the profile is signed in based on the last status response
func (p *page) signed() bool {
	return p.status.GetSignedIn()
}

// Builds the ordered list of rows for the current status and playback state
func (p *page) order() []row {
	if !p.loaded {
		return nil
	}
	rows := []row{{kind: rowAccount}}
	if p.signed() && p.player != nil {
		rows = append(rows, row{kind: rowPlaying})
		if p.player.GetActive() {
			rows = append(rows, row{kind: rowVolume}, row{kind: rowShuffle}, row{kind: rowRepeat})
		}
	}
	for _, d := range p.devices {
		rows = append(rows, row{kind: rowDevice, device: d})
	}
	everyday, _ := p.options.Own(spotifyconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{kind: rowSetting, setting: setting})
	}
	p.advanced, p.opening = nil, nil
	if cells, open, ok := p.options.OwnAdvanced(spotifyconfig.Key); ok {
		p.advanced, p.opening = cells, open
		rows = append(rows, row{kind: rowAdvanced})
	}
	return rows
}

// Formats table cells for row r
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch r.kind {
	case rowAccount:
		switch {
		case p.signed():
			who := render.CleanLine(strs.Filled(p.status.GetName(), p.status.GetUser(), "your account"))
			return []string{"Account", "", render.Good("Signed in as "+who, t)}
		case p.status.GetRefused() != "":
			return []string{"Account", "", render.Bad("Signed out by Spotify", t)}
		case p.status.GetSigning() != "":
			return []string{"Account", "", render.Warm("Signing in...", t)}
		}
		return []string{"Account", "", render.Dim("Not signed in", t)}
	case rowPlaying:
		item := p.player.GetItem()
		switch {
		case !p.player.GetActive() || item == nil:
			return []string{"Now playing", "", ""}
		case p.player.GetPlaying():
			return []string{"Now playing", render.Good(t.Glyphs.Live, t), itemLine(item) + render.Dim(" · "+progress(p.player), t)}
		}
		return []string{"Now playing", render.Dim(t.Glyphs.Hollow, t), itemLine(item) + render.Dim(" · paused, "+progress(p.player), t)}
	case rowVolume:
		volume := p.player.GetDevice().GetVolume()
		// Omit volume when the device does not report it
		if volume < 0 {
			return []string{"Volume", "", ""}
		}
		return []string{"Volume", "", strconv.Itoa(int(volume)) + "% on " + render.CleanLine(p.player.GetDevice().GetName())}
	case rowShuffle:
		return []string{"Shuffle", p.kit.Mark(true, p.player.GetShuffle()), strs.OnOff(p.player.GetShuffle())}
	case rowRepeat:
		return []string{"Repeat", "", map[string]string{"off": "Off", "track": "The track", "context": "The album or playlist"}[p.player.GetRepeat()]}
	case rowDevice:
		d := r.device
		state := render.CleanLine(strings.ToLower(d.GetType()))
		if d.GetVolume() >= 0 {
			state += ", " + strconv.Itoa(int(d.GetVolume())) + "%"
		}
		if d.GetRestricted() {
			state += ", can't be controlled"
		}
		return []string{render.CleanLine(d.GetName()), p.kit.Mark(true, d.GetActive()), render.Dim(state, t)}
	case rowSetting:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// Formats an item as "<name> by <artist>" when available
func itemLine(item *spotifyv1.Item) string {
	name, by := render.CleanLine(item.GetName()), render.CleanLine(item.GetBy())
	if by == "" {
		return name
	}
	return name + " by " + by
}

// Formats playback progress (e.g. "1:02 of 3:45")
func progress(player *spotifyv1.PlayerResponse) string {
	clock := func(ms int64) string {
		seconds := max(ms, 0) / 1000
		return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
	}
	return clock(player.GetProgressMs()) + " of " + clock(player.GetItem().GetDurationMs())
}

// Returns detail lines for the selected row
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch r.kind {
	case rowAccount:
		if !p.signed() {
			lines := []string{"Signs this profile in to Spotify in your browser."}
			if refused := render.CleanLine(p.status.GetRefused()); refused != "" {
				lines = append(lines, render.Warm(strs.Full(refused), t))
			}
			return append(lines, render.Dim("Spotify signs you in through your own app. Create an app at "+spotifyconfig.Dashboard+
				" with the Redirect address below and Web API checked, and enter its Client ID below.", t))
		}
		lines := []string{"This profile is signed in to Spotify."}
		if missing := p.status.GetMissing(); len(missing) > 0 {
			lines = append(lines, render.Warm("Missing required permissions: "+strings.Join(missing, ", ")+". Reconnect to grant them.", t))
		}
		if !p.status.GetRenews() {
			lines = append(lines, render.Warm("Sign-in cannot renew automatically.", t))
		}
		return lines
	case rowPlaying:
		item := p.player.GetItem()
		if item == nil {
			return []string{"Open Spotify on a phone, computer or speaker to play from there. Playing music from icebath needs Spotify Premium."}
		}
		lines := []string{itemLine(item)}
		if album := render.CleanLine(item.GetAlbum()); album != "" {
			lines = append(lines, render.Dim("From "+album, t))
		}
		if context := render.CleanLine(p.player.GetContext()); context != "" {
			lines = append(lines, render.Dim("Playing from "+context, t))
		}
		return lines
	case rowVolume:
		return []string{"The volume of the active device, in steps of 10."}
	case rowShuffle:
		return []string{"Plays the album or playlist in random order."}
	case rowRepeat:
		return []string{"Cycles between off, the album or playlist, and the track."}
	case rowDevice:
		name := render.CleanLine(r.device.GetName())
		if r.device.GetActive() {
			return []string{"Playback is on " + name + "."}
		}
		return []string{"Moves playback to " + name + "."}
	case rowSetting:
		return p.options.Detail(r.setting)
	}
	return nil
}

// Returns key hints for the selected row
func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	switch r := p.rows[i]; r.kind {
	case rowAccount:
		if p.signed() {
			return []wm.Hint{{Action: "hub.use", Label: "reconnect"}, {Action: "hub.remove", Label: "sign out"}}
		}
		return []wm.Hint{{Action: "hub.use", Label: "sign in"}}
	case rowPlaying:
		return []wm.Hint{{Action: "hub.use", Label: "play/pause"}, {Action: "spotify.next"}, {Action: "spotify.previous"}}
	case rowVolume:
		return []wm.Hint{{Action: "hub.use", Label: "set"}, {Action: "spotify.quieter"}, {Action: "spotify.louder"}}
	case rowShuffle, rowRepeat:
		return []wm.Hint{{Action: "hub.use", Label: "change"}}
	case rowDevice:
		if r.device.GetActive() {
			return nil
		}
		return []wm.Hint{{Action: "hub.use", Label: "play here"}}
	case rowSetting:
		return p.options.Hints(r.setting)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// Returns the action handlers map for the screen
func (p *page) actions() map[string]func(*cards.List, int) tea.Cmd {
	return map[string]func(*cards.List, int) tea.Cmd{
		"hub.use": func(l *cards.List, i int) tea.Cmd {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; r.kind {
			case rowAccount:
				return p.signin()
			case rowPlaying:
				return p.control("toggle", "", "")
			case rowVolume:
				return p.volume()
			case rowShuffle:
				return p.control("shuffle", strs.OnOff(!p.player.GetShuffle()), "")
			case rowRepeat:
				return p.control("repeat", "", "")
			case rowDevice:
				if r.device.GetActive() {
					return nil
				}
				return p.control("transfer", "play", r.device.GetId())
			case rowSetting:
				return p.options.Change(r.setting)
			case rowAdvanced:
				if p.opening != nil {
					return p.opening()
				}
			}
			return nil
		},
		"hub.remove": func(l *cards.List, i int) tea.Cmd {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; r.kind {
			case rowAccount:
				if !p.signed() {
					return nil
				}
				l.Confirm(cards.Question{Text: "Sign this profile out of Spotify?", Verb: "Sign out", Deletes: true}, p.signout)
			case rowSetting:
				return p.options.Reset(l, r.setting)
			}
			return nil
		},
		"hub.refresh": func(*cards.List, int) tea.Cmd {
			p.hub.Busy("Loading Spotify...")
			return tea.Batch(p.options.Load(nil), p.load())
		},
		"spotify.toggle":   func(*cards.List, int) tea.Cmd { return p.control("toggle", "", "") },
		"spotify.next":     func(*cards.List, int) tea.Cmd { return p.control("next", "", "") },
		"spotify.previous": func(*cards.List, int) tea.Cmd { return p.control("previous", "", "") },
		"spotify.louder":   func(*cards.List, int) tea.Cmd { return p.control("volume", "+10", "") },
		"spotify.quieter":  func(*cards.List, int) tea.Cmd { return p.control("volume", "-10", "") },
		"spotify.shuffle":  func(*cards.List, int) tea.Cmd { return p.control("shuffle", "", "") },
		"spotify.repeat":   func(*cards.List, int) tea.Cmd { return p.control("repeat", "", "") },
	}
}

// Fetches account status, playback state, and devices, showing a toast on the first failure after a good read
func (p *page) load() tea.Cmd {
	p.asked++
	at := p.asked
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		status, err := p.service.Status(ctx, &spotifyv1.StatusRequest{Profile: p.profile})
		var player *spotifyv1.PlayerResponse
		var devices []*spotifyv1.Device
		problem := ""
		if err == nil && status.GetSignedIn() {
			var failed error
			if player, failed = p.service.Player(ctx, &spotifyv1.PlayerRequest{Profile: p.profile}); failed == nil {
				var listed *spotifyv1.DevicesResponse
				if listed, failed = p.service.Devices(ctx, &spotifyv1.DevicesRequest{Profile: p.profile}); failed == nil {
					devices = listed.GetDevices()
				}
			}
			if failed != nil {
				problem = lang.Reason(failed)
			}
		}
		return func() tea.Cmd {
			if at < p.heard {
				return nil
			}
			p.heard = at
			if !p.loaded {
				p.hub.Quiet()
			}
			var told string
			switch {
			case err != nil && p.err == nil:
				told = lang.Reason(err)
			case err == nil && problem != "" && p.problem == "":
				told = problem
			}
			p.loaded, p.err = true, err
			if err == nil {
				p.status, p.player, p.devices, p.problem = status, player, devices, problem
			}
			p.list.Refresh()
			if told != "" {
				return p.hub.Fail(told)
			}
			return nil
		}
	})
}

// Starts periodic refresh polling while the list is visible
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		if !p.hub.Holds(p.list) || !p.hub.Shown() {
			p.watching = false
			return nil
		}
		return tea.Batch(p.load(), p.tick())
	})
}

// Runs a playback control command and reloads status
func (p *page) control(verb, value, device string) tea.Cmd {
	if !p.signed() {
		return p.hub.Fail("Sign in to Spotify first from the Account row.")
	}
	p.hub.Busy("Updating Spotify...")
	return tui.Call(p.hub, func() (*spotifyv1.ControlResponse, error) {
		return p.service.Control(p.kit.Env.Ctx, &spotifyv1.ControlRequest{Profile: p.profile, Verb: verb, Value: value, Device: device})
	}, func(response *spotifyv1.ControlResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetSaid()), p.load())
	})
}

// Prompts for a target volume percentage
func (p *page) volume() tea.Cmd {
	field := cards.Field{Label: "Volume", Help: "A number from 0 to 100.", Select: true,
		Value: strconv.Itoa(max(int(p.player.GetDevice().GetVolume()), 0))}
	return p.kit.Ask(p.hub, "Set the volume", field, "Set", func(text string) tea.Cmd {
		return p.control("volume", strings.TrimSpace(text), "")
	})
}

// Prompts for a Client ID if unset, then launches the sign-in flow
func (p *page) signin() tea.Cmd {
	if strings.TrimSpace(p.status.GetClientId()) == "" {
		field := cards.Field{Label: "Client ID", Help: "Create an app at " + spotifyconfig.Dashboard + " with redirect address " +
			p.status.GetRedirect() + " and Web API checked, then paste its Client ID here."}
		return p.kit.Ask(p.hub, "Your Spotify app", field, "Sign in", func(text string) tea.Cmd {
			id := strings.TrimSpace(text)
			if id == "" {
				return p.hub.Fail("No Client ID was entered.")
			}
			p.hub.Busy("Saving Client ID...")
			return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
				return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: spotifyconfig.ClientID, Value: strconv.Quote(id)})
			}, func(*configv1.SetResponse) tea.Cmd {
				p.hub.Quiet()
				p.status.ClientId = id
				return tea.Batch(p.options.Load(nil), p.signinPage())
			})
		})
	}
	return p.signinPage()
}

func (p *page) signinPage() tea.Cmd {
	return signin(p.kit, p.hub, p.service, p.profile, func(name, failure string) tea.Cmd {
		if failure != "" {
			return tea.Batch(p.hub.Fail(failure), p.load())
		}
		return tea.Batch(p.hub.Done("Signed in to Spotify as "+strs.Filled(name, "your account")+"."), p.load())
	})
}

// Signs out the profile and reminds the user where to revoke app access on Spotify
func (p *page) signout() tea.Cmd {
	p.hub.Busy("Signing out...")
	return tui.Call(p.hub, func() (*spotifyv1.SignOutResponse, error) {
		return p.service.SignOut(p.kit.Env.Ctx, &spotifyv1.SignOutRequest{Profile: p.profile})
	}, func(out *spotifyv1.SignOutResponse) tea.Cmd {
		// Signing out removes local credentials; Spotify keeps app access until revoked online
		said := "Signed out of Spotify. Spotify still allows the Client ID's app until you revoke it at " + spotifyconfig.Apps + "."
		if !out.GetRemoved() {
			said = "This profile was not signed in to Spotify."
		}
		return tea.Batch(p.hub.Done(said), p.load())
	})
}

// Runs a /spotify command from the screen, showing short output as a toast or multi-line output on a page
func (p *page) command(words string) tea.Cmd {
	if strings.EqualFold(words, "signin") || strings.EqualFold(words, "login") {
		return tui.Call(p.hub, func() (*spotifyv1.StatusResponse, error) {
			return p.service.Status(p.kit.Env.Ctx, &spotifyv1.StatusRequest{Profile: p.profile})
		}, func(status *spotifyv1.StatusResponse) tea.Cmd {
			p.status = status
			return p.signin()
		})
	}
	return tui.Call(p.hub, func() (*spotifyv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &spotifyv1.CommandRequest{Profile: p.profile, Line: words})
	}, func(response *spotifyv1.CommandResponse) tea.Cmd {
		said := strings.TrimSpace(render.Clean(response.GetSaid()))
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		lines := strings.Split(said, "\n")
		answer := cards.NewPage(p.kit.Env, cards.PageSpec{Title: "/spotify " + render.CleanLine(words), Key: Screen + ":said", Lines: func(int) []string { return lines }})
		return tea.Batch(p.hub.Push(answer), p.load())
	})
}
