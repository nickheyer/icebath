package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Theme,
		Global: true,
		Title:  "Theme",
		About:  "Style, light or dark, motion and backdrop",
		Group:  config.GroupApp,
		Order:  25,
		Settings: []config.Setting{
			{Key: Style, Title: "Style", About: "Which colors and borders this app draws with.", Default: theme.DefaultName,
				Picks: PickStyle, Slash: "style"},
			{Key: Direction, Title: "Direction", About: "Whether this app is drawn right to left for a language written so.",
				Help: "Keep it left to right in a terminal that turns right to left text around by itself.", Default: "",
				Options: config.Options(
					config.Option{Value: "", Title: "Automatic", About: "Right to left for Arabic and the other languages written so"},
					config.Option{Value: LeftToRight, Title: "Left to right", About: "Always, whatever the language"},
				)},
			{Key: Indicator, Title: "Busy indicator", About: "Symbols of the spinners shown while something works.",
				Default: toggle.IndicatorUnicode, Slash: "indicator", Options: config.Options(
					config.Option{Value: toggle.IndicatorUnicode, Title: "Unicode", About: "The wheel of the style worn"},
					config.Option{Value: toggle.IndicatorEmoji, Title: "Emoji", About: "The phases of the moon"},
					config.Option{Value: toggle.IndicatorASCII, Title: "ASCII", About: "Plain strokes, for any terminal"},
				)},
			{Key: Mode, Title: "Light or dark", About: "Whether this app wears the style or the light style.", Default: ModeAuto,
				Help: "Like the terminal asks the terminal the color of the background, as the app opens and each time the terminal comes to " +
					"the front.",
				Options: config.Options(
					config.Option{Value: ModeAuto, Title: "Like the terminal", About: "The light style on a light terminal, the style on a dark one"},
					config.Option{Value: ModeLight, Title: "Light", About: "The light style always"},
					config.Option{Value: ModeDark, Title: "Dark", About: "The style always"},
				)},
			{Key: Light, Title: "Light style", About: "The style this app wears on a light background.", Default: LightDefault,
				Picks: PickStyle},
			{Key: Motion, Title: "Animations", About: "Let windows slide, grow and fade as they open, move and close.",
				Help: "Off sets every window in place at once, for a slow terminal or for eyes that rest better so.", Default: true,
				Advanced: true},
			{Key: Comet, Title: "Focus comet", About: "Run a light round the frame of the window in front.",
				Help: "It shows while Animations is on, in every style but plain.", Default: false, Advanced: true},
		},
	}, {
		Key:    Key,
		Global: true,
		Title:  "Keyboard",
		About:  "The keys of this app",
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Option, Title: "Option as alt", About: "Use the Option key of a Mac as Alt in shortcuts.",
				Help: "Turn this on when alt shortcuts do nothing in your Mac terminal.", Default: false, Slash: "keys"},
			{Key: LeaderWait, Title: "Leader wait", About: "How long the keys after the leader key wait to be pressed.",
				Help:    "The leader is ctrl+x until you change it in Shortcuts. Esc closes the keys after it at any time.",
				Default: time.Duration(0), Zero: "Until a key", Min: config.Bound(0), Max: config.Bound(time.Minute), Unit: time.Millisecond,
				Slash: "keys"},
			{Key: Keys, Title: "Shortcuts", About: "Shortcuts you changed from their defaults.", Default: map[string]any{}, Internal: true,
				Slash: "keys",
				Entry: &config.Entry{Noun: "shortcut", Name: "Action", Fields: []config.Setting{
					{Title: "Keys", About: "The keys that run the action.", Default: []string{}},
				}}},
		},
	}, {
		Key:    Frames,
		Parent: Key,
		Title:  "Frames",
		About:  "How fast the app draws, to find what slows it",
		Order:  90,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: FrameRate, Title: "Readout", About: "Show in the corner how many frames a second the app draws.", Default: false,
				Advanced: true, Apply: config.Restart, Env: []string{"ICEBATH_TUI_FPS"}},
			{Key: FrameLog, Title: "Log", About: "Write how long each slow frame took to a file.", Default: false, Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_LOG"}},
			{Key: FrameLogFloor, Title: "Threshold", About: "Frames drawn faster than this stay out of the log.", Help: "Zero logs every frame.",
				Default: 2 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_THRESHOLD"}},
			{Key: FrameLogFile, Title: "File", About: "The file the log is written to.", Zero: "A new one in the logs folder of the profile each run",
				Default: "", Path: &config.Path{Kind: config.PathFile}, Advanced: true,
				Apply: config.Restart, Env: []string{"ICEBATH_TUI_FRAME_FILE"}},
		},
	}, {
		Key:    Mouse,
		Parent: Key,
		Title:  "Mouse",
		About:  "What of the mouse and the taps the app follows",
		Order:  80,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Tracking, Title: "Tracking", About: "Which moves of the mouse the app takes, from the terminal it runs in.",
				Help: "Off leaves selecting and copying text with the mouse to your terminal.", Default: wm.MouseAll,
				Options: func() []config.Option {
					return []config.Option{
						{Value: wm.MouseAll, Title: "Every move", About: "Hover, clicks, drags and the wheel"},
						{Value: wm.MouseClicks, Title: "Clicks and the wheel", About: "Clicks, drags and the wheel, no hover"},
						{Value: wm.MouseOff, Title: "Off", About: "The terminal keeps the mouse to itself"},
					}
				},
				Env: []string{"ICEBATH_TUI_MOUSE"}, Slash: "mouse"},
			{Key: TermuxLayout, Title: "Termux layout", About: "Leave the mouse to Termux when the app runs there, so a tap brings up the keyboard.",
				Help: "Outside Termux this does nothing.", Default: true, Advanced: true, Env: []string{"ICEBATH_TUI_TERMUX_MODE"}},
			{Key: Scroll, Title: "Scroll speed", About: "How many rows one step of the mouse wheel scrolls.",
				Help: "A fast turn of the wheel scrolls faster from there.", Default: 1.0, Counts: "rows", Least: config.Num(0.1),
				Most: config.Num(20), Env: []string{"ICEBATH_TUI_SCROLL_SPEED"}, Advanced: true},
		},
	}})
	cfg.Register(backdrop())
	cfg.Register(prompt())
	cfg.Register(quit())
	cfg.Register(window())
}
