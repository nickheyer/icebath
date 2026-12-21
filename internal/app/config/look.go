package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Additional Theme settings for color mode, light style, animations, and focus comet.
const (
	Mode   = Theme + ".mode"
	Light  = Theme + ".light"
	Motion = Theme + ".motion"
	Comet  = Theme + ".comet"
)

// Color mode values.
const (
	ModeAuto  = "auto"
	ModeLight = "light"
	ModeDark  = "dark"
)

// LightDefault is the default style name for light terminal backgrounds.
const LightDefault = "light"

// Scroll configures wheel step speed under Mouse.
const Scroll = Mouse + ".scroll"

// App behavior, timeout, and terminal integration settings.
const (
	Window       = Key + ".window"
	Copy         = Window + ".copy"
	StartupWait  = Window + ".startup_wait"
	RequestWait  = Window + ".request_wait"
	UTF8         = Window + ".utf8"
	UTF8Variable = "ICEBATH_WINDOWS_UTF8"
)

// Terminal clipboard sequence modes.
const (
	CopyAuto   = "auto"
	CopyAlways = "always"
	CopyNever  = "never"
)

// window returns the App behavior settings section folded into General.
func window() config.Sections {
	return config.Sections{{
		Key:    Window,
		Parent: Key,
		Title:  "App behavior",
		About:  "Startup, timeouts, and local integrations",
		Order:  75,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Copy, Title: "Terminal clipboard", About: "Use terminal clipboard escape sequence.",
				Help:    "Automatic uses the terminal clipboard over SSH when outside tmux or screen.",
				Default: CopyAuto, Env: []string{"ICEBATH_TUI_FORCE_OSC52"}, Advanced: true, Clients: []string{config.ClientTUI},
				Options: config.Options(
					config.Option{Value: CopyAuto, Title: "Automatic", About: "Detect from connection and terminal"},
					config.Option{Value: CopyAlways, Title: "Always"},
					config.Option{Value: CopyNever, Title: "Never", About: "Use only the local clipboard tool"},
				)},
			{Key: StartupWait, Title: "Connection timeout", About: "Server connection timeout at startup.",
				Help:    "Fall back to the local server if the configured server does not respond.",
				Default: 15 * time.Second, Min: config.Bound(5 * time.Second), Max: config.Bound(5 * time.Minute), Unit: time.Millisecond,
				Env: []string{"ICEBATH_STARTUP_TIMEOUT_MS"}, Scope: config.ScopeGlobal, Apply: config.Restart, Advanced: true},
			{Key: RequestWait, Title: "Request timeout", About: "Server request timeout.",
				Help:    "Offers a retry after timeout. Installs, downloads, backups, and other long operations are exempt. Live views reconnect automatically. Minimum 5 seconds.",
				Default: 2 * time.Minute, Empty: true, Min: config.Bound(0), Unit: time.Millisecond,
				Env: []string{"ICEBATH_RPC_TIMEOUT_MS"}, Scope: config.ScopeGlobal, Advanced: true},
			{Key: UTF8, Title: "Windows UTF-8", About: "Use UTF-8 in the Windows console.",
				Help: "When disabled, keep the current code page. The original code page is restored on exit.", Default: true,
				Env: []string{UTF8Variable}, Apply: config.Restart, Advanced: true, Clients: []string{config.ClientTUI, config.ClientCLI}},
			{Key: TerminalTitle, Title: "Terminal title", About: "Use the active session name for the terminal tab.",
				Help:    "Shows status, title, model, and project. Restores the previous terminal title on exit.",
				Default: true, Clients: []string{config.ClientTUI}},
			{Key: TerminalStatus, Title: "Terminal status", About: "Report whether the active session is working or waiting for input.",
				Help:    "Uses the Program Status Protocol. Terminals without support ignore it.",
				Default: true, Clients: []string{config.ClientTUI}},
			{Key: TerminalResume, Title: "Terminal resume", About: "Let the terminal reopen icebath on the same session after it restarts.",
				Help:    "Uses the Program Resume Protocol. Terminals without support ignore it.",
				Default: true, Clients: []string{config.ClientTUI}},
			{Key: Tips, Title: "Feature tips", About: "Show a tip about a feature when the app starts or a new session begins.",
				Default: true, Scope: config.ScopeGlobal},
			{Key: Notify, Title: "Notifications", About: "Events that send terminal desktop notifications.",
				Help:    "Sent when the terminal reports it is unfocused. In tmux, requires allow-passthrough.",
				Default: display.NotifyAll, Clients: []string{config.ClientTUI}, Options: config.Options(
					config.Option{Value: display.NotifyAll, Title: "Replies and input", About: "When a reply ends or the agent needs input"},
					config.Option{Value: display.NotifyWaiting, Title: "Input only", About: "When the agent needs approval or an answer"},
					config.Option{Value: display.NotifyOff, Title: "Off"},
				)},
		},
	}}
}
