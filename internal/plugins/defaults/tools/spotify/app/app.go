// The screen of Spotify: the account of the profile, signed in and out there, what plays with keys that control it, the devices of the
// account to move playback to, and the settings of Spotify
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of Spotify
const Screen = "spotify"

const spotifyContext = "spotify"

// How often what plays is read again while the screen is in view
const refresh = 5 * time.Second

var spotifyKeys = []keys.Action{
	{ID: "spotify.toggle", Context: spotifyContext, Label: "play/pause", Doc: "Play or pause what plays on Spotify", Default: []string{"p"}},
	{ID: "spotify.next", Context: spotifyContext, Label: "next", Doc: "Skip to the next track", Default: []string{"n"}},
	{ID: "spotify.previous", Context: spotifyContext, Label: "previous", Doc: "Go back to the track before", Default: []string{"b"}},
	{ID: "spotify.louder", Context: spotifyContext, Label: "louder", Doc: "Turn the volume up by ten", Default: []string{"]"}},
	{ID: "spotify.quieter", Context: spotifyContext, Label: "quieter", Doc: "Turn the volume down by ten", Default: []string{"["}},
	{ID: "spotify.shuffle", Context: spotifyContext, Label: "shuffle", Doc: "Turn shuffle on or off", Default: []string{"s"}},
	{ID: "spotify.repeat", Context: spotifyContext, Label: "repeat", Doc: "Repeat nothing, the album or playlist, or the track, by turns",
		Default: []string{"r"}},
	{ID: "spotify.signin.open", Context: signinContext, Label: "open", Doc: "Open the sign-in link in the browser on this computer",
		Default: []string{"o"}},
	{ID: "spotify.signin.copy", Context: signinContext, Label: "copy", Doc: "Copy the sign-in link", Default: []string{"c"}},
	{ID: "spotify.signin.paste", Context: signinContext, Label: "paste", Doc: "Paste the address the browser ended on, if it could not reach icebath",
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
		Short:   "Sign in to Spotify and control what plays",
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

// Kinds of row of the screen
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

// The screen of one profile, read again while it is in view
type page struct {
	kit      *tui.Kit
	service  spotifyv1connect.SpotifyServiceClient
	settings configv1connect.ConfigServiceClient
	// Profile whose account is shown, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *spotifyv1.StatusResponse
	player  *spotifyv1.PlayerResponse
	devices []*spotifyv1.Device
	// Why Spotify could not be read, empty once it was
	problem string
	loaded  bool
	err     error
	rows    []row
	// Rows of the advanced settings, and what opens them
	advanced []string
	opening  func() tea.Cmd
	watching bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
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
		Intro:   p.intro,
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
			return p.detail(p.rows[i], p.list.Cut(i, 2))
		},
		Empty: func() string {
			return tui.Waiting(p.loaded, p.err, "Spotify can't be read here.")
		},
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
	p.hub.Busy("Reading Spotify...")
	cmds := []tea.Cmd{cmd, p.options.Load(nil), p.load(), p.watch()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// Whether the profile is signed in, as the last read said
func (p *page) signed() bool {
	return p.status.GetSignedIn()
}

// Rows of the screen: the account, then what plays and the devices while signed in, then the settings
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

// What Spotify is, and while it can't be read or a sign-in can't start, why
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	lines := []string{"The agent plays, finds and keeps music on your Spotify account once this profile is signed in."}
	if unready := p.status.GetUnready(); unready != "" && !p.signed() {
		lines = append(lines, render.Warm(unready, t))
	}
	if p.problem != "" {
		lines = append(lines, render.Warm(p.problem, t))
	}
	return lines
}

// Cells of a row: what it is, a mark, and how it stands
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch r.kind {
	case rowAccount:
		switch {
		case p.signed():
			return []string{"Account", "", render.Good("Signed in as "+strs.Filled(p.status.GetName(), p.status.GetUser(), "your account"), t)}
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
			return []string{"Now playing", render.Good(t.Glyphs.Live, t), itemLine(item) + render.Dim("  "+progress(p.player), t)}
		}
		return []string{"Now playing", render.Dim(t.Glyphs.Hollow, t), itemLine(item) + render.Dim("  paused, "+progress(p.player), t)}
	case rowVolume:
		volume := p.player.GetDevice().GetVolume()
		if volume < 0 {
			return []string{"Volume", "", render.Dim("Not told by the device", t)}
		}
		return []string{"Volume", "", strconv.Itoa(int(volume)) + "% on " + p.player.GetDevice().GetName()}
	case rowShuffle:
		return []string{"Shuffle", p.kit.Mark(true, p.player.GetShuffle()), strs.OnOff(p.player.GetShuffle())}
	case rowRepeat:
		return []string{"Repeat", "", map[string]string{"off": "Off", "track": "The track", "context": "The album or playlist"}[p.player.GetRepeat()]}
	case rowDevice:
		d := r.device
		state := strings.ToLower(d.GetType())
		if d.GetVolume() >= 0 {
			state += ", " + strconv.Itoa(int(d.GetVolume())) + "%"
		}
		if d.GetRestricted() {
			state += ", can't be controlled"
		}
		return []string{d.GetName(), p.kit.Mark(true, d.GetActive()), render.Dim(state, t)}
	case rowSetting:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// Ends of an item: its name and who made it
func itemLine(item *spotifyv1.Item) string {
	if item.GetBy() == "" {
		return item.GetName()
	}
	return item.GetName() + " by " + item.GetBy()
}

// Where playback is in the item, such as 1:02 of 3:45
func progress(player *spotifyv1.PlayerResponse) string {
	clock := func(ms int64) string {
		seconds := max(ms, 0) / 1000
		return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
	}
	return clock(player.GetProgressMs()) + " of " + clock(player.GetItem().GetDurationMs())
}

// Lines under the list about the row in hand
func (p *page) detail(r row, cut bool) []string {
	t := p.kit.Env.Theme
	switch r.kind {
	case rowAccount:
		if !p.signed() {
			lines := []string{"Enter signs this profile in to Spotify in your browser."}
			if refused := p.status.GetRefused(); refused != "" {
				lines = append(lines, render.Warm(strs.Full(refused), t))
			}
			return append(lines, render.Dim("Spotify signs you in through an app of your own: make one at "+spotifyconfig.Dashboard+
				" with the Redirect address below and Web API checked, and give its Client ID below.", t))
		}
		var lines []string
		if scopes := p.status.GetScopes(); len(scopes) > 0 {
			lines = append(lines, "Permissions: "+strings.Join(scopes, ", "))
		}
		if missing := p.status.GetMissing(); len(missing) > 0 {
			lines = append(lines, render.Warm("Lacks what the tools use: "+strings.Join(missing, ", ")+". Enter signs in again to ask for it.", t))
		}
		if !p.status.GetRenews() {
			lines = append(lines, render.Warm("The sign-in does not renew by itself.", t))
		}
		return append(lines, render.Dim("Enter signs in again; the remove key signs out.", t))
	case rowPlaying:
		item := p.player.GetItem()
		if item == nil {
			return []string{"Open Spotify on a phone, computer or speaker to play from there. Playing music from icebath needs Spotify Premium."}
		}
		lines := []string{itemLine(item)}
		if album := item.GetAlbum(); album != "" {
			lines = append(lines, render.Dim("From "+album, t))
		}
		if context := p.player.GetContext(); context != "" {
			lines = append(lines, render.Dim("Playing from "+context, t))
		}
		return append(lines, render.Dim("Enter plays or pauses; n, b, [ and ] skip and set the volume.", t))
	case rowVolume:
		return []string{"Enter sets the volume; [ and ] turn it down and up by ten."}
	case rowShuffle:
		return []string{"Enter turns shuffle on or off."}
	case rowRepeat:
		return []string{"Enter repeats nothing, the album or playlist, or the track, by turns."}
	case rowDevice:
		if r.device.GetActive() {
			return []string{"Playback is on " + r.device.GetName() + "."}
		}
		return []string{"Enter moves playback to " + r.device.GetName() + "."}
	case rowSetting:
		return p.options.Detail(r.setting, cut)
	}
	return []string{"Settings of Spotify that few people change."}
}

// Buttons for the row in hand
func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	switch r := p.rows[i]; r.kind {
	case rowAccount:
		if p.signed() {
			return []wm.Hint{{Action: "hub.use", Label: "sign in again"}, {Action: "hub.remove", Label: "sign out"}}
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

// What each key does on the screen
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
			p.hub.Busy("Reading Spotify...")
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

// Reads how the account stands, then what plays and the devices while it is signed in. A read that answers after a later one is dropped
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
				problem = tui.Reason(failed)
			}
		}
		return func() tea.Cmd {
			if at < p.heard {
				return nil
			}
			p.heard = at
			p.hub.Quiet()
			p.loaded, p.err = true, err
			if err == nil {
				p.status, p.player, p.devices, p.problem = status, player, devices, problem
			}
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Reads Spotify again every little while, while the list is in view; the list coming back into view starts it again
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

// Runs a control of playback, says what it did along the bottom and reads Spotify again
func (p *page) control(verb, value, device string) tea.Cmd {
	if !p.signed() {
		return p.hub.Fail("Sign in to Spotify first: enter on the account row.")
	}
	p.hub.Busy("Asking Spotify...")
	return tui.Call(p.hub, func() (*spotifyv1.ControlResponse, error) {
		return p.service.Control(p.kit.Env.Ctx, &spotifyv1.ControlRequest{Profile: p.profile, Verb: verb, Value: value, Device: device})
	}, func(response *spotifyv1.ControlResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetSaid()), p.load())
	})
}

// Asks the volume to set
func (p *page) volume() tea.Cmd {
	field := cards.Field{Label: "Volume", Help: "A number from 0 to 100.", Select: true,
		Value: strconv.Itoa(max(int(p.player.GetDevice().GetVolume()), 0))}
	return p.kit.Ask(p.hub, "Set the volume", field, "Set", func(text string) tea.Cmd {
		return p.control("volume", strings.TrimSpace(text), "")
	})
}

// Signs the profile in: the Client ID asked first when none is set, then the sign-in on a page of its own
func (p *page) signin() tea.Cmd {
	if strings.TrimSpace(p.status.GetClientId()) == "" {
		field := cards.Field{Label: "Client ID", Help: "Make an app at " + spotifyconfig.Dashboard + " with the redirect address " +
			p.status.GetRedirect() + " and Web API checked, then copy its Client ID here."}
		return p.kit.Ask(p.hub, "Your Spotify app", field, "Sign in", func(text string) tea.Cmd {
			id := strings.TrimSpace(text)
			if id == "" {
				return p.hub.Fail("No Client ID was given, so nothing changed.")
			}
			p.hub.Busy("Keeping the Client ID...")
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

// Signs the profile out, saying where the access the app was given is taken back
func (p *page) signout() tea.Cmd {
	p.hub.Busy("Signing out...")
	return tui.Call(p.hub, func() (*spotifyv1.SignOutResponse, error) {
		return p.service.SignOut(p.kit.Env.Ctx, &spotifyv1.SignOutRequest{Profile: p.profile})
	}, func(out *spotifyv1.SignOutResponse) tea.Cmd {
		// Signing out forgets the sign-in kept here; the access Spotify gave the app stays until the person takes it back there
		said := "Signed out of Spotify. Spotify still lets the app of the Client ID in until you take it back at " + spotifyconfig.Apps + "."
		if !out.GetRemoved() {
			said = "This profile was not signed in to Spotify."
		}
		return tea.Batch(p.hub.Done(said), p.load())
	})
}

// Runs words typed after /spotify on the screen: a short answer along the bottom, a longer one on a page of its own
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
		said := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		lines := strings.Split(said, "\n")
		answer := cards.NewPage(p.kit.Env, cards.PageSpec{Title: "/spotify " + words, Key: Screen + ":said", Lines: func(w int) []string {
			var out []string
			for _, line := range lines {
				out = append(out, strings.Split(render.Wrap(line, max(w, 8)), "\n")...)
			}
			return out
		}})
		return tea.Batch(p.hub.Push(answer), p.load())
	})
}
