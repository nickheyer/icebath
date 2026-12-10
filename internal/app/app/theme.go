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

// themeScreen handles /theme [auto|light|dark], updating color mode or reporting the active style and terminal background.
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
			return kit.WM.Toast("Invalid theme mode "+mode+". Use auto, light, or dark.", wm.Warn, wm.DefaultToastTTL)
		},
	}
}

// Formats the active style and detected terminal background for /theme with no arguments.
func wearing(kit *tui.Kit) string {
	active := strs.Capital(kit.Worn())
	dark, known := kit.Dark()
	switch {
	case !known:
		return "Using " + active + " (terminal background unknown)."
	case dark:
		return "Using " + active + " (dark terminal background)."
	}
	return "Using " + active + " (light terminal background)."
}
