package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// themeScreen is the /theme screen, named after the alpha command. It sets the Color mode setting to auto, light or dark, which picks
// between the light-background style and the main style to match the terminal background, or always picks one of them. With no argument,
// it reports the style in use and the reason
func themeScreen(settings configv1connect.ConfigServiceClient) tui.Screen {
	return tui.Screen{
		ID:    "theme",
		Group: tui.GroupApp,
		Order: 71,
		Title: "Light or dark",
		Short: "Use a light or dark theme, or match your terminal",
		Slash: []string{"theme"},
		Usage: "[auto|light|dark]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			mode := strings.ToLower(strings.TrimSpace(argument))
			switch mode {
			case "":
				return kit.WM.Toast(wearing(kit), wm.Info, wm.DefaultToastTTL)
			case appconfig.ModeAuto, appconfig.ModeLight, appconfig.ModeDark:
				return keep(kit, settings, appconfig.Mode, strconv.Quote(mode))
			}
			return kit.WM.Toast(mode+" is not a theme mode. Give auto, light or dark.", wm.Warn, wm.DefaultToastTTL)
		},
	}
}

// Returns the /theme reply with no argument: a sentence with the style in use and the background that the terminal reported, dark or
// light, or a note that the terminal did not report its background
func wearing(kit *tui.Kit) string {
	worn := strs.Capital(kit.Worn())
	dark, told := kit.Dark()
	switch {
	case !told:
		return worn + " is in use, and your terminal did not report its background."
	case dark:
		return worn + " is in use, and your terminal has a dark background."
	}
	return worn + " is in use, and your terminal has a light background."
}
