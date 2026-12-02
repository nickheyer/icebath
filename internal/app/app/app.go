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
			Short: "Suspend icebath to the shell, where fg brings it back",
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
			Short: "Change the colors and borders the app draws with",
			Slash: []string{"style"},
			Usage: "[name]",
			Open: func(kit *tui.Kit, name string) tea.Cmd {
				if name = strings.TrimSpace(name); name == "" {
					return kit.Open(configapp.Edit, appconfig.Style)
				}
				look, known := kit.Env.Styles.Named(name)
				if !known {
					return kit.WM.Toast("There is no style named "+name+". The styles are "+strs.And(kit.Env.Styles.Names())+".", wm.Warn,
						wm.DefaultToastTTL)
				}
				return keep(kit, settings, appconfig.Style, strconv.Quote(look.Name))
			},
			// The styles a person may wear, as /style [name] is completed, the one worn said so
			Values: func(kit *tui.Kit, _ string, _ []string) []cards.Offer {
				var out []cards.Offer
				for _, name := range kit.Env.Styles.Names() {
					about := "a style"
					if name == kit.Env.Theme.Name {
						about = "the style worn now"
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
			Short:   "Change the keys that run each action, here or as a file",
			Slash:   []string{"keys"},
			Aliases: []string{"keybindings"},
			Usage:   "[words to search | edit | export [file] | import <file> | reload | reset | option on|off]",
			Actions: leaderKeys,
			Open:    func(kit *tui.Kit, argument string) tea.Cmd { return keysCommand(kit, settings, argument) },
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				appconfig.Option: func(_ *tui.Kit, value string) tea.Cmd {
					keys.SetOption(app.On(value))
					return nil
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
			Short: "Draw the whole screen again",
			Slash: []string{"redraw"},
			Open: func(kit *tui.Kit, _ string) tea.Cmd {
				kit.WM.Repaint()
				return tea.ClearScreen
			},
		},
	}, (&switches{settings: settings}).screens()...)
}

// What follows the settings of Theme: the style the app wears, the light style and whether it is worn, whether the windows move and a
// comet runs round the one in front, and what each picture of the backdrop of a new chat is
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
		// A light runs round the frame of the window in front, which wakes the frames that carry it
		appconfig.Comet: func(kit *tui.Kit, value string) tea.Cmd {
			kit.WM.SetCascade(app.On(value))
			return kit.WM.Wake()
		},
		// The app is drawn right to left for a language written so, unless it is kept left to right
		appconfig.Direction: func(kit *tui.Kit, value string) tea.Cmd {
			var direction string
			yaml.Unmarshal([]byte(value), &direction)
			kit.WM.Mirror(direction != appconfig.LeftToRight)
			return nil
		},
	}
	for key, slot := range appconfig.Backdrops() {
		follows[key] = func(kit *tui.Kit, value string) tea.Cmd { return backdrop(kit, slot, value) }
	}
	return follows
}

// Text a value holds as YAML, such as the name of a style or a mode
func scalar(value string) string {
	var text string
	yaml.Unmarshal([]byte(value), &text)
	return strings.TrimSpace(text)
}

// What a value of a setting of the backdrop says a picture is: icebath's, none, or a file
func pictureOf(value string) string {
	var picture string
	yaml.Unmarshal([]byte(value), &picture)
	return strings.TrimSpace(picture)
}

// A picture of the backdrop was set, or the app started with it: new chats draw their backdrop from the pictures as they are now, every
// card drawn again once as a new look has them. A file that can't be drawn is looked at off the UI loop and said in a toast; one that
// can be is said nothing of, and nothing reaches the UI loop for it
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

// What the row of a picture of the backdrop shows: icebath, None, or the file
func shownPicture(ask tui.Ask) string {
	picture := pictureOf(ask.Values[ask.Key])
	if picture == brand.None {
		return "None"
	}
	return picture
}

// Picker of a picture of the backdrop: icebath's, none, or a file to name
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
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
		Rows: func() [][]string {
			return [][]string{
				{kit.Mark(true, current == brand.Own), brand.Own, ""},
				{kit.Mark(true, current == brand.None), "None", ""},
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
				switch i {
				case 0:
					return pick(brand.Own)
				case 1:
					return pick(brand.None)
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
	switch {
	case file != "":
		list.Select(2)
	case current == brand.None:
		list.Select(1)
	}
	return hub.Push(list)
}

// Saves the value of a setting of the profile in use as its control in Settings does, saying in a toast what that control says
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
				why := strings.TrimSuffix(tui.Reason(err), ".")
				return kit.WM.Toast("The change was not saved. The error was: "+why+".", wm.Error, wm.DefaultToastTTL)
			}
			told := now.GetTitle() + " is now " + now.GetShown() + "."
			return tea.Batch(kit.Changed(key, now.GetValue()), kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL))
		}
	})
}

// A value of the style setting and the name of the style it holds
type styleValue struct {
	value, name string
}

// The style setting as last read, which the row of the style asks for on every paint of its page
var lastStyle atomic.Pointer[styleValue]

// Name of the style a value of the setting holds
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

// What the row of the style setting shows: the style's name with a capital first letter, or the text that names a variable as ${NAME} as it
// is written
func shownStyle(ask tui.Ask) string {
	var written string
	if yaml.Unmarshal([]byte(ask.Values[ask.Key]), &written) == nil && config.Referencing(written) {
		return strings.TrimSpace(written)
	}
	return strs.Capital(styleOf(ask.Values[ask.Key]))
}

// Picker of the style the app draws with, from every style it has: those of the kit and those the profile and its extensions bring
func pickStyle(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	current := styleOf(ask.Values[ask.Key])
	looks := kit.Env.Styles.All()
	// The styles never change while the list shows, so their rows are made once for each style worn and handed back as the very rows while
	// it stays on, which the list takes as rows that did not change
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
		Intro: func() []string {
			if len(ask.Intro) > 0 {
				return ask.Intro
			}
			return []string{"The colors and borders the app draws with."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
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
		Empty: func() string { return "There is no style." },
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
