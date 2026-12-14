package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Words of /style that name an action rather than a style.
const (
	styleList = "list"
	styleUse  = "use"
	styleSet  = "set"
)

// styleUsage explains /style when its words do not fit.
const styleUsage = "Usage: /style [name], /style list, /style use <name>, or /style set <color> <#rrggbb> [style]."

// styleScreen handles /style: it opens the style picker, wears a style, lists the styles the profile can wear, or changes one color
// of a style through the server so every window repaints.
func styleScreen(settings configv1connect.ConfigServiceClient, styles appv1connect.AppServiceClient) tui.Screen {
	return tui.Screen{
		ID:    "style",
		Group: tui.GroupApp,
		Order: 70,
		Title: "Style",
		Short: "Change colors and borders",
		Slash: []string{"style"},
		Usage: "[name | list | use <name> | set <color> <#rrggbb> [style]]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			words := strings.Fields(argument)
			first := ""
			if len(words) > 0 {
				first = strings.ToLower(words[0])
			}
			switch {
			case len(words) == 0:
				return kit.Open(configapp.Edit, appconfig.Style)
			case first == styleList && len(words) == 1:
				return listStyles(kit, styles)
			case first == styleUse && len(words) == 2:
				return wearStyle(kit, settings, words[1])
			case first == styleSet && (len(words) == 3 || len(words) == 4):
				named := ""
				if len(words) == 4 {
					named = words[3]
				}
				return paintStyle(kit, styles, words[1], words[2], named)
			case first == styleList || first == styleUse || first == styleSet || len(words) > 1:
				return kit.WM.Toast(styleUsage, wm.Warn, wm.DefaultToastTTL)
			}
			return wearStyle(kit, settings, words[0])
		},
		// Values completes /style: its action words and style names first, color names after set, and style names after use or set's color hex.
		Values: func(kit *tui.Kit, _ string, words []string) []cards.Offer {
			offeredStyles := func() []cards.Offer {
				names := kit.Env.Styles.Names()
				out := make([]cards.Offer, 0, len(names))
				for _, name := range names {
					about := "style"
					if name == kit.Env.Theme.Name {
						about = "current style"
					}
					out = append(out, cards.Offer{Text: name, Meta: about})
				}
				return out
			}
			switch len(words) {
			case 0:
				return append([]cards.Offer{
					{Text: styleUse, Meta: "wear a style"},
					{Text: styleList, Meta: "list styles"},
					{Text: styleSet, Meta: "change one color"},
				}, offeredStyles()...)
			case 1:
				switch strings.ToLower(words[0]) {
				case styleUse:
					return offeredStyles()
				case styleSet:
					parts := stylefile.Parts()
					out := make([]cards.Offer, 0, len(parts))
					for _, part := range parts {
						out = append(out, cards.Offer{Text: part, Meta: "color"})
					}
					return out
				}
			case 3:
				if strings.ToLower(words[0]) == styleSet {
					return offeredStyles()
				}
			}
			return nil
		},
		Pickers: map[string]tui.Picker{
			appconfig.PickStyle:   {Open: pickStyle, Shown: shownStyle},
			appconfig.PickPicture: {Open: pickPicture, Shown: shownPicture},
		},
		Follows: themed(),
	}
}

// wearStyle saves name as the active style after checking the window knows it.
func wearStyle(kit *tui.Kit, settings configv1connect.ConfigServiceClient, name string) tea.Cmd {
	look, known := kit.Env.Styles.Named(name)
	if !known {
		return kit.WM.Toast("Unknown style "+name+". Available styles: "+strs.And(kit.Env.Styles.Names())+".", wm.Warn,
			wm.DefaultToastTTL)
	}
	return keep(kit, settings, appconfig.Style, strconv.Quote(look.Name))
}

// listStyles shows every style the profile can wear, where each comes from, and which is active.
func listStyles(kit *tui.Kit, styles appv1connect.AppServiceClient) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := styles.Styles(kit.Env.Ctx, &appv1.StylesRequest{})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not list styles: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
			}
			var listed []string
			for _, style := range response.GetStyles() {
				listed = append(listed, styleLine(style))
			}
			return kit.WM.Toast("Styles: "+strings.Join(listed, ", ")+".", wm.Info, wm.DefaultToastTTL)
		}
	})
}

// styleLine describes one style for /style list: its name, where it comes from unless built in, and whether it is active.
func styleLine(style *appv1.Style) string {
	line := style.GetName()
	switch style.GetSource() {
	case appv1.StyleSource_STYLE_SOURCE_PROFILE:
		line += " (profile file " + style.GetFile() + ")"
	case appv1.StyleSource_STYLE_SOURCE_EXTENSION:
		line += " (extension " + style.GetExtension() + ")"
	}
	if style.GetActive() {
		line += " [active]"
	}
	return line
}

// paintStyle changes one color of a style, the active one when named is empty, and reports where the color was saved.
func paintStyle(kit *tui.Kit, styles appv1connect.AppServiceClient, part, color, named string) tea.Cmd {
	if named == "" {
		named = kit.Worn()
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := styles.Paint(kit.Env.Ctx, &appv1.PaintRequest{Style: named, Part: part, Color: color})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not change the style: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error,
					wm.DefaultToastTTL)
			}
			said := "Set " + strings.ToLower(part) + " to " + color + " in " + response.GetFile() + "."
			if response.GetForked() {
				said += " Switched to the style " + response.GetStyle() + " so the built-in style stays as it was."
			}
			return kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL)
		}
	})
}
