package tty

import "strings"

// Identity describes the terminal where a program runs, read from its environment, and any multiplexer or SSH link between the program and
// the terminal. The app reads every terminal capability from this one identification, for images and notifications alike.
type Identity struct {
	// Name is the lower-case name of a recognized terminal: kitty, ghostty, wezterm, konsole, rio, vscode, iterm, mintty, hyper, foot, xterm,
	// mlterm, alacritty, warp, apple, urxvt, vte, linux or dumb. For any other terminal it is TERM in lower case, and it is empty when TERM is
	// unset.
	Name string
	// Tmux reports whether the program runs inside tmux. tmux passes a wrapped sequence through to the outer terminal only while its
	// allow-passthrough option is on.
	Tmux bool
	// Screen reports whether the program runs inside GNU screen and not inside tmux
	Screen bool
	// Remote reports whether the program runs over SSH, with the terminal on another computer
	Remote bool
}

// Identify reads the terminal from the environment. It checks a specific TERM first, then the variables that terminals with a generic TERM
// set, then TERM_PROGRAM, and then the variables that a terminal leaves for its child processes. A terminal started inside another terminal
// inherits those variables from the parent, so they come last and lose to every fresher sign.
func Identify(getenv func(string) string) Identity {
	id := Identity{Tmux: getenv("TMUX") != "", Remote: getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" || getenv("SSH_CLIENT") != ""}
	id.Screen = !id.Tmux && getenv("STY") != ""
	id.Name = named(getenv)
	return id
}

// named returns the terminal name from the environment, or TERM in lower case when no other variable identifies the terminal.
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

// titles maps each recognized terminal name to the display title for that terminal.
var titles = map[string]string{
	"kitty": "kitty", "ghostty": "Ghostty", "wezterm": "WezTerm", "konsole": "Konsole", "rio": "Rio", "vscode": "the VS Code terminal",
	"iterm": "iTerm2", "mintty": "mintty", "hyper": "Hyper", "foot": "foot", "xterm": "xterm", "mlterm": "mlterm", "alacritty": "Alacritty",
	"warp": "Warp", "apple": "macOS Terminal", "urxvt": "urxvt", "vte": "a VTE terminal", "linux": "the Linux console",
	"dumb": "a dumb terminal",
}

// Title returns the display title for the terminal. A recognized terminal gets its known title, any other terminal gets its Name, which is
// the lower-case TERM value, and a terminal without a name gets "this terminal".
func (i Identity) Title() string {
	if title, ok := titles[i.Name]; ok {
		return title
	}
	if i.Name != "" {
		return i.Name
	}
	return "this terminal"
}

// Opening returns a terminal title for the start of a sentence. A title that opens with "the", "a" or "this" gets a capital first letter.
// A terminal name keeps the casing that the terminal itself uses, so kitty stays lower case.
func Opening(title string) string {
	for _, lead := range []string{"the ", "a ", "this "} {
		if strings.HasPrefix(title, lead) {
			return strings.ToUpper(title[:1]) + title[1:]
		}
	}
	return title
}

// Wrap wraps seq so that it passes through tmux or GNU screen to the outer terminal. Without either multiplexer it returns seq unchanged.
func (i Identity) Wrap(seq string) string {
	switch {
	case i.Tmux:
		return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
	case i.Screen:
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}
