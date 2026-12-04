package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Settings of the look of the app beside the style, in Theme: whether it wears the style or the one for a light background, which style
// that is, whether its windows move as they open, move and close, and whether a comet runs round the frame of the window in front
const (
	Mode   = Theme + ".mode"
	Light  = Theme + ".light"
	Motion = Theme + ".motion"
	Comet  = Theme + ".comet"
)

// Values of Mode: as the background of the terminal is, or one of the two always
const (
	ModeAuto  = "auto"
	ModeLight = "light"
	ModeDark  = "dark"
)

// Style worn on a light background unless Light style names another
const LightDefault = "light"

// Rows one step of the mouse wheel scrolls before a fast turn of it speeds up, in Mouse
const Scroll = Mouse + ".scroll"

// Settings of the window and its terminal: whether copies write the terminal's clipboard sequence, how long the window waits for the server
// it is set to use as it opens and for the answer to each request, and the code page of the console of Windows
const (
	Window       = Key + ".window"
	Copy         = Window + ".copy"
	StartupWait  = Window + ".startup_wait"
	RequestWait  = Window + ".request_wait"
	UTF8         = Window + ".utf8"
	UTF8Variable = "ICEBATH_WINDOWS_UTF8"
)

// Values of Copy: as the connection suggests, always, or never
const (
	CopyAuto   = "auto"
	CopyAlways = "always"
	CopyNever  = "never"
)

// Section of the window and its terminal, folded into General
func window() config.Sections {
	return config.Sections{{
		Key:    Window,
		Parent: Key,
		Title:  "Window",
		About:  "Terminal and server connections",
		Order:  75,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Copy, Title: "Terminal clipboard", About: "Use the terminal's clipboard escape sequence.",
				Help:    "Automatic uses the terminal clipboard over SSH when outside tmux or screen.",
				Default: CopyAuto, Env: []string{"ICEBATH_TUI_FORCE_OSC52"}, Advanced: true, Options: config.Options(
					config.Option{Value: CopyAuto, Title: "Automatic", About: "Detect from the connection and terminal"},
					config.Option{Value: CopyAlways, Title: "Always"},
					config.Option{Value: CopyNever, Title: "Never", About: "Use only the local clipboard tool"},
				)},
			{Key: StartupWait, Title: "Connection timeout", About: "Server connection timeout at startup.",
				Help:    "Fall back to the local server if the configured server does not respond.",
				Default: 15 * time.Second, Min: config.Bound(5 * time.Second), Max: config.Bound(5 * time.Minute), Unit: time.Millisecond,
				Env: []string{"ICEBATH_TUI_STARTUP_TIMEOUT_MS"}, Apply: config.Restart, Advanced: true},
			{Key: RequestWait, Title: "Request timeout", About: "Server request timeout.",
				Help:    "Offers a retry after timeout. Installs, downloads, backups, and other long operations are exempt. Live views reconnect automatically. Minimum 5 seconds.",
				Default: 2 * time.Minute, Empty: true, Min: config.Bound(0), Unit: time.Millisecond,
				Env: []string{"ICEBATH_TUI_RPC_TIMEOUT_MS"}, Advanced: true},
			{Key: UTF8, Title: "Windows UTF-8", About: "Use UTF-8 in the Windows console.",
				Help: "When disabled, keep the current code page. The original code page is restored on exit.", Default: true,
				Env: []string{UTF8Variable}, Apply: config.Restart, Advanced: true},
			{Key: TerminalTitle, Title: "Terminal title", About: "Use the active session's name for the terminal tab.",
				Help:    "Shows status, title, model, and project. Restores the previous terminal title on exit.",
				Default: true},
			{Key: TerminalStatus, Title: "Terminal status", About: "Report whether the active session is working or waiting for input.",
				Help:    "Uses the Program Status Protocol. Supporting terminals can show this on the tab; other terminals ignore it.",
				Default: true},
			{Key: Notify, Title: "Notifications", About: "When to send desktop notifications through the terminal.",
				Help:    "Sent when the terminal reports it is unfocused. In tmux, requires allow-passthrough.",
				Default: tui.NotifyAll, Options: config.Options(
					config.Option{Value: tui.NotifyAll, Title: "Replies and input", About: "When a reply ends or the agent needs input"},
					config.Option{Value: tui.NotifyWaiting, Title: "Input only", About: "When the agent needs approval or an answer"},
					config.Option{Value: tui.NotifyOff, Title: "Off"},
				)},
		},
	}}
}
