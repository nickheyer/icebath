package app

import (
	"cmp"
	"strconv"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	settings := configv1connect.NewConfigServiceClient(conn)
	return append([]tui.Screen{
		{
			ID:    "palette",
			Short: "Search all commands",
			Slash: []string{"palette"},
			Open:  func(kit *tui.Kit, _ string) tea.Cmd { return kit.WM.OpenPalette() },
		},
		{
			ID:    keys.SuspendID,
			Short: "Suspend icebath, use fg to resume",
			Slash: []string{"suspend"},
			Open:  func(kit *tui.Kit, _ string) tea.Cmd { return kit.WM.Run(keys.SuspendID) },
		},
		generalPage(settings),
		promptScreen(),
		terminalSetupScreen(),
		themeScreen(settings),
		windowScreen(),
		{
			ID:    "style",
			Group: tui.GroupApp,
			Order: 70,
			Title: "Style",
			Short: "Change colors and borders",
			Slash: []string{"style"},
			Usage: "[name]",
			Open: func(kit *tui.Kit, name string) tea.Cmd {
				if name = strings.TrimSpace(name); name == "" {
					return kit.Open(configapp.Edit, appconfig.Style)
				}
				look, known := kit.Env.Styles.Named(name)
				if !known {
					return kit.WM.Toast("There is no style "+name+". The styles are "+strs.And(kit.Env.Styles.Names())+".", wm.Warn,
						wm.DefaultToastTTL)
				}
				return keep(kit, settings, appconfig.Style, strconv.Quote(look.Name))
			},
			// Styles a user can choose when /style [name] is completed. The current style is marked
			Values: func(kit *tui.Kit, _ string, _ []string) []cards.Offer {
				var out []cards.Offer
				for _, name := range kit.Env.Styles.Names() {
					about := "a style"
					if name == kit.Env.Theme.Name {
						about = "the current style"
					}
					out = append(out, cards.Offer{Text: name, Meta: about})
				}
				return out
			},
			Pickers: map[string]tui.Picker{
				appconfig.PickStyle:   {Open: pickStyle, Shown: shownStyle},
				appconfig.PickPicture: {Open: pickPicture, Shown: shownPicture},
			},
			Follows: themed(),
		},
		{
			ID:      "keys",
			Group:   tui.GroupApp,
			Order:   60,
			Title:   "Shortcuts",
			Short:   "Edit, import or export keyboard shortcuts",
			Slash:   []string{"keys"},
			Aliases: []string{"keybindings"},
			Usage:   "[words to search | edit | export [file] | import <file> | reload | reset | option on|off | vi on|off]",
			Actions: leaderKeys,
			Open:    func(kit *tui.Kit, argument string) tea.Cmd { return keysCommand(kit, settings, argument) },
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				appconfig.Option: func(_ *tui.Kit, value string) tea.Cmd {
					keys.SetOption(app.On(value))
					return nil
				},
				// The message box of every session and room window edits with vi keys from the start and the moment the switch changes,
				// and every card hears that the keys changed
				appconfig.Vim: func(kit *tui.Kit, value string) tea.Cmd {
					kit.Env.Keys.SetVi(app.On(value))
					return rebound
				},
				appconfig.LeaderWait: func(kit *tui.Kit, value string) tea.Cmd {
					kit.WM.SetLeaderWait(leaderWait(value))
					return nil
				},
			},
		},
		{
			ID:    "redraw",
			Group: tui.GroupApp,
			Order: 80,
			Title: "Redraw",
			Short: "Redraw the screen",
			Slash: []string{"redraw"},
			Open: func(kit *tui.Kit, _ string) tea.Cmd {
				kit.WM.Repaint()
				return tea.ClearScreen
			},
		},
	}, (&switches{settings: settings}).screens()...)
}

// rebound tells every card that the keys changed, so each message box binds its keys again
func rebound() tea.Msg { return keys.ChangedMsg{} }

// Follows the Theme settings: the style, the light style and the color mode, window animations, the comet around the active window, and
// each backdrop picture for new sessions
func themed() map[string]func(*tui.Kit, string) tea.Cmd {
	follows := map[string]func(*tui.Kit, string) tea.Cmd{
		appconfig.Style: func(kit *tui.Kit, value string) tea.Cmd {
			return kit.Look(func(looks *tui.Looks) { looks.Style = scalar(value) })
		},
		appconfig.Light: func(kit *tui.Kit, value string) tea.Cmd {
			return kit.Look(func(looks *tui.Looks) { looks.Light = scalar(value) })
		},
		appconfig.Mode: func(kit *tui.Kit, value string) tea.Cmd {
			return kit.Look(func(looks *tui.Looks) { looks.Mode = scalar(value) })
		},
		// Windows slide, grow and fade, or are set in place at once
		appconfig.Motion: func(kit *tui.Kit, value string) tea.Cmd {
			motion := 0.0
			if app.On(value) {
				motion = 1
			}
			kit.WM.SetMotion(motion)
			return nil
		},
		// A light runs around the active window's border. Turning it on wakes the frames that draw it
		appconfig.Comet: func(kit *tui.Kit, value string) tea.Cmd {
			kit.WM.SetCascade(app.On(value))
			return kit.WM.Wake()
		},
		// The app is drawn right to left for a right-to-left language, unless the setting keeps it left to right
		appconfig.Direction: func(kit *tui.Kit, value string) tea.Cmd {
			var direction string
			yaml.Unmarshal([]byte(value), &direction)
			kit.WM.Mirror(direction != appconfig.LeftToRight)
			return nil
		},
	}
	for key, picture := range appconfig.Backdrops() {
		slot := slotOf(picture)
		follows[key] = func(kit *tui.Kit, value string) tea.Cmd { return backdrop(kit, slot, value) }
	}
	return follows
}

// Kit size for each backdrop size a setting gives
var backdropSizes = map[string]brand.Size{appconfig.SizeLarge: brand.Large, appconfig.SizeMedium: brand.Medium, appconfig.SizeSmall: brand.Small}

// Kit slot for the picture a backdrop setting keeps
func slotOf(picture appconfig.Backdrop) brand.Slot {
	return brand.Slot{Logo: picture.Logo, Size: backdropSizes[picture.Size]}
}

// Text in a YAML value, for example a style name or a mode
func scalar(value string) string {
	var text string
	yaml.Unmarshal([]byte(value), &text)
	return strings.TrimSpace(text)
}

// Reads the picture from a backdrop setting's value: icebath's picture, no picture, or a file
func pictureOf(value string) string {
	var picture string
	yaml.Unmarshal([]byte(value), &picture)
	return strings.TrimSpace(picture)
}

// Applies a backdrop picture after it was set, and at startup. New sessions draw their backdrop from the current pictures, and every card
// is drawn again once, the same way a new look redraws them. A file that can't be drawn is checked off the UI loop and reported in a
// toast. A file that draws well reports nothing, and nothing reaches the UI loop for it
func backdrop(kit *tui.Kit, slot brand.Slot, value string) tea.Cmd {
	brand.Put(slot, pictureOf(value))
	kit.WM.Repaint()
	return tui.Behind(func() func() tea.Cmd {
		err := brand.Check(slot)
		if err == nil {
			return nil
		}
		return func() tea.Cmd { return kit.WM.Toast(strs.Full(err.Error()), wm.Warn, wm.DefaultToastTTL) }
	})
}

// shownPicture returns the picture's name or file, or an empty text when no picture is set.
func shownPicture(ask tui.Ask) string {
	return pictureOf(ask.Values[ask.Key])
}

// Opens the picker for a backdrop picture: icebath's picture, or a file path to type. The empty key clears the setting, and then no
// picture is drawn
func pickPicture(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	current := pictureOf(ask.Values[ask.Key])
	file := ""
	if current != brand.Own && current != brand.None {
		file = current
	}
	title := cmp.Or(ask.Title, "Picture")
	var list *cards.List
	pick := func(picture string) tea.Cmd {
		return tea.Batch(hub.Close(list), ask.Done(map[string]string{ask.Key: strconv.Quote(picture)}))
	}
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   kit.Env.Theme.Glyphs.Settings,
		Key:     "pick:picture:" + ask.Key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return ask.Intro },
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows: func() [][]string {
			return [][]string{
				{kit.Mark(true, current == brand.Own), brand.Own, ""},
				{kit.Mark(true, file != ""), "File", render.Dim(file, kit.Env.Theme)},
			}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "choose"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i == 0 {
					return pick(brand.Own)
				}
				field := cards.Field{Label: "File", Value: file, Select: true, Path: cards.PathFile, Check: func(typed string) string {
					if err := brand.Probe(strings.TrimSpace(typed)); err != nil {
						return strs.Full(err.Error())
					}
					return ""
				}}
				return kit.Ask(hub, title, field, "Use", pick)
			},
		},
	})
	if file != "" {
		list.Select(1)
	}
	cmd := hub.Push(list)
	kit.Emptying(hub, list, ask, current)
	return cmd
}

// Saves a setting value for the profile in use the way its control in Settings does, and shows the same toast that control shows
func keep(kit *tui.Kit, settings configv1connect.ConfigServiceClient, key, value string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		_, err := settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		var now *configv1.Setting
		if err == nil {
			var response *configv1.GetResponse
			if response, err = settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: key}); err == nil {
				now = response.GetSetting()
			}
		}
		return func() tea.Cmd {
			if err != nil {
				why := strings.TrimSuffix(lang.Reason(err), ".")
				return kit.WM.Toast("Could not save the change: "+why+".", wm.Error, wm.DefaultToastTTL)
			}
			told := now.GetTitle() + " is now " + now.GetShown() + "."
			return tea.Batch(kit.Changed(key, now.GetValue()), kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL))
		}
	})
}

// A style setting value with the style name inside it
type styleValue struct {
	value, name string
}

// The style setting from the last read. The style row asks for it every time its page is painted
var lastStyle atomic.Pointer[styleValue]

// Style name inside a setting value
func styleOf(value string) string {
	if last := lastStyle.Load(); last != nil && last.value == value {
		return last.name
	}
	var name string
	yaml.Unmarshal([]byte(value), &name)
	name = strings.ToLower(strings.TrimSpace(name))
	lastStyle.Store(&styleValue{value: value, name: name})
	return name
}

// Text for the style setting's row: the style name with a capital first letter, or the written text when it refers to a variable as
// ${NAME}
func shownStyle(ask tui.Ask) string {
	var written string
	if yaml.Unmarshal([]byte(ask.Values[ask.Key]), &written) == nil && config.Referencing(written) {
		return strings.TrimSpace(written)
	}
	return strs.Capital(styleOf(ask.Values[ask.Key]))
}

// Opens the picker for the app's style, with every style available: the kit's styles and the styles the profile and its extensions bring
func pickStyle(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	current := styleOf(ask.Values[ask.Key])
	looks := kit.Env.Styles.All()
	// The styles never change while the list is open, so the rows are built once for the current style and the same slice is returned while
	// that style stays on. The list treats an unchanged slice as unchanged rows
	var rows [][]string
	var worn theme.ID
	var list *cards.List
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   cmp.Or(ask.Title, "Style"),
		Glyph:   kit.Env.Theme.Glyphs.Settings,
		Key:     "pick:style",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return ask.Intro },
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows: func() [][]string {
			t := kit.Env.Theme
			if rows != nil && worn == t.ID() {
				return rows
			}
			worn, rows = t.ID(), make([][]string, len(looks))
			for i, look := range looks {
				rows[i] = []string{kit.Mark(true, look.Name == current), strs.Capital(look.Name), render.Dim(look.About, t)}
			}
			return rows
		},
		Empty: func() string { return "No styles yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: cmp.Or(strings.ToLower(ask.Verb), "choose")}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(hub.Close(list), ask.Done(map[string]string{ask.Key: strconv.Quote(looks[i].Name)}))
			},
		},
	})
	for i, look := range looks {
		if look.Name == current {
			list.Select(i)
		}
	}
	return hub.Push(list)
}
