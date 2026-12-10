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
					return kit.WM.Toast("Unknown style "+name+". Available styles: "+strs.And(kit.Env.Styles.Names())+".", wm.Warn,
						wm.DefaultToastTTL)
				}
				return keep(kit, settings, appconfig.Style, strconv.Quote(look.Name))
			},
			// Values returns available styles for /style completion, marking the active one.
			Values: func(kit *tui.Kit, _ string, _ []string) []cards.Offer {
				var out []cards.Offer
				for _, name := range kit.Env.Styles.Names() {
					about := "style"
					if name == kit.Env.Theme.Name {
						about = "current style"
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
				// Sync the vi-mode toggle across message boxes and notify cards when keybindings change.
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

// rebound notifies cards that keybindings changed so message boxes rebind their keys.
func rebound() tea.Msg { return keys.ChangedMsg{} }

// themed returns change handlers for Theme settings (styles, color mode, animations, focus comet, direction, and backdrops).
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
		// Toggle window open, move, and close animations.
		appconfig.Motion: func(kit *tui.Kit, value string) tea.Cmd {
			motion := 0.0
			if app.On(value) {
				motion = 1
			}
			kit.WM.SetMotion(motion)
			return nil
		},
		// Toggle the animated border comet on the active window and wake rendering.
		appconfig.Comet: func(kit *tui.Kit, value string) tea.Cmd {
			kit.WM.SetCascade(app.On(value))
			return kit.WM.Wake()
		},
		// Mirror the layout for RTL languages unless forced left-to-right.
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

// backdropSizes maps config size names to brand sizes.
var backdropSizes = map[string]brand.Size{appconfig.SizeLarge: brand.Large, appconfig.SizeMedium: brand.Medium, appconfig.SizeSmall: brand.Small}

// slotOf maps a backdrop config entry to its brand slot.
func slotOf(picture appconfig.Backdrop) brand.Slot {
	return brand.Slot{Logo: picture.Logo, Size: backdropSizes[picture.Size]}
}

// scalar unmarshals a trimmed YAML string scalar.
func scalar(value string) string {
	var text string
	yaml.Unmarshal([]byte(value), &text)
	return strings.TrimSpace(text)
}

// pictureOf unmarshals a backdrop image setting ("icebath", "", or a file path).
func pictureOf(value string) string {
	var picture string
	yaml.Unmarshal([]byte(value), &picture)
	return strings.TrimSpace(picture)
}

// backdrop applies a backdrop image setting, repaints cards, and validates custom image files off the UI loop.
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

// shownPicture formats the backdrop setting value for display.
func shownPicture(ask tui.Ask) string {
	return pictureOf(ask.Values[ask.Key])
}

// pickPicture opens the backdrop image picker ("icebath" default or custom file path).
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

// keep saves a config setting and displays a confirmation or error toast.
func keep(kit *tui.Kit, settings configv1connect.ConfigServiceClient, key, value string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		_, err := settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		var current *configv1.Setting
		if err == nil {
			var response *configv1.GetResponse
			if response, err = settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: key}); err == nil {
				current = response.GetSetting()
			}
		}
		return func() tea.Cmd {
			if err != nil {
				why := strings.TrimSuffix(lang.Reason(err), ".")
				return kit.WM.Toast("Could not save change: "+why+".", wm.Error, wm.DefaultToastTTL)
			}
			msg := current.GetTitle() + " set to " + current.GetShown() + "."
			return tea.Batch(kit.Changed(key, current.GetValue()), kit.WM.Toast(msg, wm.Success, wm.DefaultToastTTL))
		}
	})
}

// styleValue caches a parsed style name for its raw YAML setting value.
type styleValue struct {
	value, name string
}

// lastStyle caches the most recently parsed style setting to avoid re-parsing on every paint.
var lastStyle atomic.Pointer[styleValue]

// styleOf extracts the lowercased style name from a YAML setting value.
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

// shownStyle formats the style setting for display, preserving ${VAR} references.
func shownStyle(ask tui.Ask) string {
	var written string
	if yaml.Unmarshal([]byte(ask.Values[ask.Key]), &written) == nil && config.Referencing(written) {
		return strings.TrimSpace(written)
	}
	return strs.Capital(styleOf(ask.Values[ask.Key]))
}

// pickStyle opens the theme style picker listing built-in, profile, and extension styles.
func pickStyle(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	current := styleOf(ask.Values[ask.Key])
	looks := kit.Env.Styles.All()
	// Cache rows per theme ID so the list treats identical slices as unchanged.
	var rows [][]string
	var active theme.ID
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
			if rows != nil && active == t.ID() {
				return rows
			}
			active, rows = t.ID(), make([][]string, len(looks))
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
