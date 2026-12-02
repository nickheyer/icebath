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

// Screen of /theme, alpha's word: whether the app wears its light style or its style, like the terminal or always one, saved as Light or
// dark; bare, what it wears now and why
func themeScreen(settings configv1connect.ConfigServiceClient) tui.Screen {
	return tui.Screen{
		ID:    "theme",
		Group: tui.GroupApp,
		Order: 71,
		Title: "Light or dark",
		Short: "Wear the light style or the style, like the terminal or always",
		Slash: []string{"theme"},
		Usage: "[auto|light|dark]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			switch mode := strings.ToLower(strings.TrimSpace(argument)); mode {
			case "":
				return kit.WM.Toast(wearing(kit), wm.Info, wm.DefaultToastTTL)
			case appconfig.ModeAuto, appconfig.ModeLight, appconfig.ModeDark:
				return keep(kit, settings, appconfig.Mode, strconv.Quote(mode))
			}
			return kit.WM.Toast("Usage: /theme [auto|light|dark]. Auto wears the light style on a light terminal and the style on a dark one.",
				wm.Warn, wm.DefaultToastTTL)
		},
	}
}

// What the app wears and why: the style by its name, and whether the terminal's background decided it, as it was told
func wearing(kit *tui.Kit) string {
	worn := strs.Capital(kit.Worn())
	dark, told := kit.Dark()
	switch {
	case !told:
		return "The app wears " + worn + ". The terminal has not said whether its background is light or dark."
	case dark:
		return "The app wears " + worn + ". The terminal's background is dark."
	}
	return "The app wears " + worn + ". The terminal's background is light."
}
