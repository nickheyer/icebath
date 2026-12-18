package tty

import (
	"strings"
	"sync"
)

// Identity describes the detected terminal emulator and any multiplexer or SSH session wrapping it.
type Identity struct {
	// Name is the lowercase identifier of the detected terminal (e.g., kitty, ghostty, wezterm), or lowercase TERM.
	Name string
	// Tmux reports whether the process is running inside tmux.
	Tmux bool
	// Screen reports whether the process is running inside GNU screen (and not tmux).
	Screen bool
	// Remote reports whether the session is running over SSH.
	Remote bool
}

// Identify detects the terminal identity from environment variables, checking specific TERM values before inherited variables.
func Identify(getenv func(string) string) Identity {
	id := Identity{Tmux: getenv("TMUX") != "", Remote: getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" || getenv("SSH_CLIENT") != ""}
	id.Screen = !id.Tmux && getenv("STY") != ""
	id.Name = named(getenv)
	return id
}

// named resolves the lowercase terminal identifier from getenv.
func named(getenv func(string) string) string {
	term := strings.ToLower(getenv("TERM"))
	prog := strings.ToLower(getenv("TERM_PROGRAM"))
	switch {
	case strings.HasPrefix(term, "xterm-kitty"):
		return "kitty"
	case term == "xterm-ghostty":
		return "ghostty"
	case term == "foot" || strings.HasPrefix(term, "foot-"):
		return "foot"
	case strings.HasPrefix(term, "alacritty"):
		return "alacritty"
	case strings.HasPrefix(term, "mlterm"):
		return "mlterm"
	case strings.HasPrefix(term, "rxvt-unicode"):
		return "urxvt"
	case term == "wezterm", term == "rio", term == "linux", term == "dumb":
		return term
	case getenv("KONSOLE_VERSION") != "":
		return "konsole"
	case getenv("XTERM_VERSION") != "":
		return "xterm"
	case prog == "ghostty", prog == "wezterm", prog == "vscode", prog == "rio", prog == "mintty", prog == "hyper":
		return prog
	case prog == "warpterminal":
		return "warp"
	case prog == "apple_terminal":
		return "apple"
	case strings.Contains(prog, "iterm"):
		return "iterm"
	case getenv("KITTY_WINDOW_ID") != "":
		return "kitty"
	case getenv("GHOSTTY_RESOURCES_DIR") != "":
		return "ghostty"
	case getenv("WEZTERM_PANE") != "":
		return "wezterm"
	case strings.EqualFold(getenv("LC_TERMINAL"), "iTerm2"):
		return "iterm"
	case getenv("ALACRITTY_WINDOW_ID") != "", getenv("ALACRITTY_SOCKET") != "":
		return "alacritty"
	case getenv("MLTERM") != "":
		return "mlterm"
	case getenv("VTE_VERSION") != "":
		return "vte"
	}
	return term
}

// titles maps recognized terminal identifiers to display names, built on first use.
var titles = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"kitty": "kitty", "ghostty": "Ghostty", "wezterm": "WezTerm", "konsole": "Konsole", "rio": "Rio", "vscode": "the VS Code terminal",
		"iterm": "iTerm2", "mintty": "mintty", "hyper": "Hyper", "foot": "foot", "xterm": "xterm", "mlterm": "mlterm",
		"alacritty": "Alacritty", "warp": "Warp", "apple": "macOS Terminal", "urxvt": "urxvt", "vte": "a VTE terminal",
		"linux": "the Linux console", "dumb": "a dumb terminal",
	}
})

// Title returns the display name for the terminal, falling back to i.Name or "this terminal".
func (i Identity) Title() string {
	if title, ok := titles()[i.Name]; ok {
		return title
	}
	if i.Name != "" {
		return i.Name
	}
	return "this terminal"
}

// Opening capitalizes leading articles ("the", "a", "this") for sentence starts while preserving brand casing.
func Opening(title string) string {
	for _, lead := range []string{"the ", "a ", "this "} {
		if strings.HasPrefix(title, lead) {
			return strings.ToUpper(title[:1]) + title[1:]
		}
	}
	return title
}

// Wrap wraps seq in tmux or GNU screen passthrough escapes when applicable.
func (i Identity) Wrap(seq string) string {
	switch {
	case i.Tmux:
		return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
	case i.Screen:
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}
