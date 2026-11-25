package tty

import "strings"

// The terminal a program runs in as its environment names it, and what stands between the two: the one identification of the terminal the
// app reads what it supports by, its images and its notifications alike
type Identity struct {
	// Name of a terminal known by name, lower case: kitty, ghostty, wezterm, konsole, rio, vscode, iterm, mintty, hyper, foot, xterm, mlterm,
	// alacritty, warp, apple, urxvt, vte, linux or dumb; else TERM lower cased, empty where the environment names none
	Name string
	// tmux stands between the program and the terminal, which passes a sequence on to the terminal under it while its allow-passthrough
	// option is on
	Tmux bool
	// GNU screen stands between them, tmux not
	Screen bool
	// The program runs over SSH, the terminal on another computer
	Remote bool
}

// The terminal the environment names: by a specific TERM first, then by the marks of terminals that keep TERM generic, then by
// TERM_PROGRAM, then by marks a terminal leaves its children, which a terminal started inside another inherits, so those of a parent lose
// to fresher ones
func Identify(getenv func(string) string) Identity {
	id := Identity{Tmux: getenv("TMUX") != "", Remote: getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" || getenv("SSH_CLIENT") != ""}
	id.Screen = !id.Tmux && getenv("STY") != ""
	id.Name = named(getenv)
	return id
}

// Name of the terminal the environment names, TERM lower cased for one known by no other mark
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

// What a person calls each terminal known by name
var titles = map[string]string{
	"kitty": "kitty", "ghostty": "Ghostty", "wezterm": "WezTerm", "konsole": "Konsole", "rio": "Rio", "vscode": "the terminal of VS Code",
	"iterm": "iTerm2", "mintty": "mintty", "hyper": "Hyper", "foot": "foot", "xterm": "xterm", "mlterm": "mlterm", "alacritty": "Alacritty",
	"warp": "Warp", "apple": "Terminal of macOS", "urxvt": "urxvt", "vte": "a terminal of VTE", "linux": "the console of Linux",
	"dumb": "a dumb terminal",
}

// The terminal as a person calls it: the name of one known by name, else what its TERM says, else this terminal
func (i Identity) Title() string {
	if title, ok := titles[i.Name]; ok {
		return title
	}
	if i.Name != "" {
		return i.Name
	}
	return "this terminal"
}

// A terminal's title opening a sentence: a name stays as its terminal writes it, words before one start with a capital
func Opening(title string) string {
	for _, lead := range []string{"the ", "a ", "this "} {
		if strings.HasPrefix(title, lead) {
			return strings.ToUpper(title[:1]) + title[1:]
		}
	}
	return title
}

// The sequence wrapped to pass through tmux or GNU screen to the terminal under it, the same text with neither
func (i Identity) Wrap(seq string) string {
	switch {
	case i.Tmux:
		return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
	case i.Screen:
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}
