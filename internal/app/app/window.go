package app

import (
	"strconv"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// windowScreen applies terminal graphics, clipboard escape sequence, and scroll speed settings as they change.
func windowScreen() tui.Screen {
	return tui.Screen{ID: "app.window", Follows: map[string]func(*tui.Kit, string) tea.Cmd{
		toolsconfig.InlineImages: func(kit *tui.Kit, value string) tea.Cmd {
			kit.Env.Graphics.SetMode(scalar(value))
			return nil
		},
		appconfig.Copy: func(_ *tui.Kit, value string) tea.Cmd {
			switch scalar(value) {
			case appconfig.CopyAlways:
				on := true
				clip.ForceSequence(&on)
			case appconfig.CopyNever:
				off := false
				clip.ForceSequence(&off)
			default:
				clip.ForceSequence(nil)
			}
			return nil
		},
		appconfig.Scroll: func(_ *tui.Kit, value string) tea.Cmd {
			rows, err := strconv.ParseFloat(scalar(value), 64)
			if err != nil {
				rows = 1
			}
			wheel.SetSpeed(rows)
			return nil
		},
	}}
}
