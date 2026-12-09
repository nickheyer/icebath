package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Theme,
		Global: true,
		Title:  "Theme",
		About:  "Colors, animation and backgrounds",
		Group:  config.GroupApp,
		Order:  25,
		Settings: []config.Setting{
			{Key: Style, Title: "Style", About: "App colors and borders.", Default: stylefile.DefaultName,
				Picks: PickStyle, Slash: "style"},
			{Key: Direction, Title: "Direction", About: "Use a right-to-left layout for supported languages.",
				Help: "Use left-to-right if your terminal already reorders right-to-left text.", Default: DirectionAuto,
				Options: config.Options(
					config.Option{Value: DirectionAuto, Title: "Automatic", About: "Match the language's writing direction"},
					config.Option{Value: LeftToRight, Title: "Left to right", About: "Use for every language"},
				)},
			{Key: Indicator, Title: "Busy indicator", About: "Spinner symbols shown during activity.",
				Default: display.IndicatorUnicode, Slash: "indicator", Options: config.Options(
					config.Option{Value: display.IndicatorUnicode, Title: "Unicode", About: "Current style's spinner"},
					config.Option{Value: display.IndicatorEmoji, Title: "Emoji", About: "The phases of the moon"},
					config.Option{Value: display.IndicatorASCII, Title: "ASCII", About: "Plain strokes, for any terminal"},
				)},
			{Key: Mode, Title: "Color mode", About: "Use a light or dark theme.", Default: ModeAuto,
				Help: "Automatic checks the terminal background at startup and whenever it regains " +
					"focus.",
				Options: config.Options(
					config.Option{Value: ModeAuto, Title: "Automatic", About: "Match the terminal background"},
					config.Option{Value: ModeLight, Title: "Light"},
					config.Option{Value: ModeDark, Title: "Dark"},
				)},
			{Key: Light, Title: "Light style", About: "Style for light backgrounds.", Default: LightDefault,
				Picks: PickStyle},
			{Key: Motion, Title: "Animations", About: "Animate window opening, movement, and closing.",
				Help: "Disable for reduced motion or better performance on slow terminals.", Default: true,
				Advanced: true},
			{Key: Comet, Title: "Focus comet", About: "Animate a light around the active window's border.",
				Help: "Requires Animations and a style other than plain.", Default: false, Advanced: true},
		},
	}, {
		Key:    Key,
		Global: true,
		Title:  "Keyboard",
		About:  "Keyboard shortcuts",
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Option, Title: "Option as Alt", About: "Use the Mac Option key as Alt for shortcuts.",
				Help: "Enable if Alt shortcuts do not work in your Mac terminal.", Default: false, Slash: "keys"},
			{Key: Vim, Title: "Vi keys", About: "Edit the message box with vi keys.",
				Help: "Esc goes to normal mode and i goes back to typing. The mode shows above the message box.", Default: false,
				Slash: "keys"},
			{Key: LeaderWait, Title: "Leader timeout", About: "Time allowed to complete a leader shortcut.",
				Help:    "The default leader is ctrl+x. Change it in Shortcuts. Esc closes the shortcut menu.",
				Default: time.Duration(0), Empty: true, Min: config.Bound(0), Max: config.Bound(time.Minute), Unit: time.Millisecond,
				Slash: "keys"},
			{Key: Keys, Title: "Shortcuts", About: "Shortcuts you changed from their defaults.", Default: map[string]any{}, Internal: true,
				Slash: "keys",
				Entry: &config.Entry{Noun: "shortcut", Name: "Action", Fields: []config.Setting{
					{Title: "Keys", About: "Key combination for this action.", Default: []string{}},
				}}},
		},
	}, {
		Key:    Frames,
		Parent: Key,
		Title:  "Frames",
		About:  "Rendering performance",
		Order:  90,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: FrameRate, Title: "Readout", About: "Show frames per second on the bar.", Default: false,
				Advanced: true, Apply: config.Restart, Env: []string{"ICEBATH_TUI_FPS"}},
			{Key: FrameLog, Title: "Log", About: "Log the duration of slow frames.", Default: false, Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_LOG"}},
			{Key: FrameLogFloor, Title: "Threshold", About: "Log frames slower than this threshold.", Help: "Zero logs every frame.",
				Default: 2 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_THRESHOLD"}},
			{Key: FrameLogFile, Title: "File", About: "Frame log file.", Empty: true,
				Help:    "Leave empty to create a new file in the profile's logs folder for each run.",
				Default: "", Path: &config.Path{Kind: config.PathFile}, Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_FILE"}},
		},
	}, {
		Key:    Mouse,
		Parent: Key,
		Title:  "Mouse",
		About:  "Mouse and touch input",
		Order:  80,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Tracking, Title: "Tracking", About: "Mouse events handled by the app.",
				Help: "Disable to use your terminal's mouse selection and copying.", Default: display.MouseClicks,
				Options: func() []config.Option {
					return []config.Option{
						{Value: display.MouseAll, Title: "All events", About: "Hover, clicks, drags and the wheel"},
						{Value: display.MouseClicks, Title: "Clicks and wheel", About: "Clicks, drags and the wheel, no hover"},
						{Value: display.MouseOff, Title: "Off", About: "Let the terminal handle mouse input"},
					}
				},
				Env: []string{"ICEBATH_TUI_MOUSE"}, Slash: "mouse"},
			{Key: TermuxLayout, Title: "Termux layout", About: "Let Termux handle taps so they open the keyboard.",
				Help: "Applies only in Termux.", Default: true, Advanced: true, Env: []string{"ICEBATH_TUI_TERMUX_MODE"}},
			{Key: Scroll, Title: "Scroll speed", About: "Rows to scroll per wheel step.",
				Help: "Fast wheel movement accelerates scrolling.", Default: 1.0, Counts: "rows", Least: config.Num(0.1),
				Most: config.Num(20), Env: []string{"ICEBATH_TUI_SCROLL_SPEED"}, Advanced: true},
		},
	}})
	cfg.Register(backdrop())
	cfg.Register(prompt())
	cfg.Register(quit())
	cfg.Register(window())
}
