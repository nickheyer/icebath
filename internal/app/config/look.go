package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Look settings in Theme besides the style: the color mode, the style for a light background, window animations, and the comet around
// the active window's border
const (
	Mode   = Theme + ".mode"
	Light  = Theme + ".light"
	Motion = Theme + ".motion"
	Comet  = Theme + ".comet"
)

// Values for Mode: follow the terminal background, always light, or always dark
const (
	ModeAuto  = "auto"
	ModeLight = "light"
	ModeDark  = "dark"
)

// Default style for a light background, used until Light style gives another
const LightDefault = "light"

// Rows that one mouse wheel step scrolls before fast wheel movement speeds it up, in Mouse
const Scroll = Mouse + ".scroll"

// Window and terminal settings: whether copies write the terminal's clipboard sequence, the wait for the configured server at startup,
// the wait for each request's answer, and the Windows console code page
const (
	Window       = Key + ".window"
	Copy         = Window + ".copy"
	StartupWait  = Window + ".startup_wait"
	RequestWait  = Window + ".request_wait"
	UTF8         = Window + ".utf8"
	UTF8Variable = "ICEBATH_WINDOWS_UTF8"
)

// Values for Copy: decide from the connection, always, or never
const (
	CopyAuto   = "auto"
	CopyAlways = "always"
	CopyNever  = "never"
)

// Returns the section for the window and its terminal, which is folded into General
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
				Help:    "Uses the Program Status Protocol. Terminals without support ignore it.",
				Default: true},
			{Key: Notify, Title: "Notifications", About: "When to send desktop notifications through the terminal.",
				Help:    "Sent when the terminal reports it is unfocused. In tmux, requires allow-passthrough.",
				Default: display.NotifyAll, Options: config.Options(
					config.Option{Value: display.NotifyAll, Title: "Replies and input", About: "When a reply ends or the agent needs input"},
					config.Option{Value: display.NotifyWaiting, Title: "Input only", About: "When the agent needs approval or an answer"},
					config.Option{Value: display.NotifyOff, Title: "Off"},
				)},
		},
	}}
}
