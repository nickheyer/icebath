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
		About:  "How the window speaks with the terminal and the server",
		Order:  75,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Copy, Title: "Terminal clipboard", About: "Whether a copy is sent through the clipboard sequence of the terminal.",
				Help:    "Automatic sends it over SSH and outside tmux or screen, where the terminal is the only clipboard there is.",
				Default: CopyAuto, Env: []string{"ICEBATH_TUI_FORCE_OSC52"}, Advanced: true, Options: config.Options(
					config.Option{Value: CopyAuto, Title: "Automatic", About: "As the connection and the terminal suggest"},
					config.Option{Value: CopyAlways, Title: "Always", About: "Every copy, whatever the connection"},
					config.Option{Value: CopyNever, Title: "Never", About: "The clipboard tool of this computer alone"},
				)},
			{Key: StartupWait, Title: "Server wait", About: "How long the window waits for the server it is set to use as it opens.",
				Help:    "A server that does not answer by then is passed over, and the window opens on icebath's own.",
				Default: 15 * time.Second, Min: config.Bound(5 * time.Second), Max: config.Bound(5 * time.Minute), Unit: time.Millisecond,
				Env: []string{"ICEBATH_TUI_STARTUP_TIMEOUT_MS"}, Apply: config.Restart, Advanced: true},
			{Key: RequestWait, Title: "Answer wait", About: "How long the window waits for the server to answer a request.",
				Help: "Then it offers to ask again. An install, a download, a backup and other long work wait as long as they take, and a " +
					"live view the server stopped answering connects again. At least 5 seconds.",
				Default: 2 * time.Minute, Zero: "No limit", Min: config.Bound(0), Unit: time.Millisecond,
				Env: []string{"ICEBATH_TUI_RPC_TIMEOUT_MS"}, Advanced: true},
			{Key: UTF8, Title: "Windows UTF-8", About: "Switch the console of Windows to UTF-8 text as icebath starts.",
				Help: "Off keeps the code page the console had. It is put back as icebath ends.", Default: true,
				Env: []string{UTF8Variable}, Apply: config.Restart, Advanced: true},
			{Key: TerminalTitle, Title: "Terminal title", About: "Name the terminal's window and tab after the chat in front.",
				Help: "A mark of whether the chat waits on you or works, then the chat's title, model and project. Your terminal's own " +
					"title comes back as icebath ends.",
				Default: true},
			{Key: TerminalStatus, Title: "Terminal status", About: "Tell the terminal whether the chat in front works or waits on you.",
				Help: "Sent by the Program Status Protocol, which the terminal may show on the tab. A terminal that does not know it lets it " +
					"pass.",
				Default: true},
			{Key: Notify, Title: "Notifications", About: "What has the terminal show a notification of the desktop.",
				Help:    "Sent while you look at another window, where the terminal says so. tmux passes them on with allow-passthrough on.",
				Default: tui.NotifyAll, Options: config.Options(
					config.Option{Value: tui.NotifyAll, Title: "Replies and waits", About: "As a reply ends, and as the agent waits on you"},
					config.Option{Value: tui.NotifyWaiting, Title: "Waits alone", About: "As the agent waits for your approval or answer"},
					config.Option{Value: tui.NotifyOff, Title: "Off", About: "None"},
				)},
		},
	}}
}
