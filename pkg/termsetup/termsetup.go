package termsetup

import (
	"strings"
)

// Terminals lists supported terminals in detection priority order: VS Code family editors, standalone terminals, then tmux.
var Terminals = []Terminal{
	{ID: "vscode", Name: "VS Code", Known: "TERM_PROGRAM is vscode, or VSCODE_GIT_IPC_HANDLE is set"},
	{ID: "cursor", Name: "Cursor", Known: "CURSOR_TRACE_ID is set, or VSCODE_GIT_ASKPASS_MAIN points into Cursor"},
	{ID: "windsurf", Name: "Windsurf", Known: "VSCODE_GIT_ASKPASS_MAIN points into Windsurf"},
	{ID: "insiders", Name: "VS Code Insiders", Known: "like VS Code, with VSCODE_GIT_ASKPASS_MAIN pointing into Insiders"},
	{ID: "vscodium", Name: "VSCodium", Known: "like VS Code, with VSCODE_GIT_ASKPASS_MAIN pointing into VSCodium"},
	{ID: "alacritty", Name: "Alacritty", Known: "ALACRITTY_WINDOW_ID or ALACRITTY_SOCKET is set, or TERM is alacritty"},
	{ID: "kitty", Name: "kitty", Known: "KITTY_WINDOW_ID is set, or TERM is xterm-kitty"},
	{ID: "wezterm", Name: "WezTerm", Known: "TERM_PROGRAM is WezTerm, or WEZTERM_PANE is set"},
	{ID: "ghostty", Name: "Ghostty", Known: "TERM_PROGRAM is ghostty, or TERM is xterm-ghostty"},
	{ID: "iterm2", Name: "iTerm2", Known: "TERM_PROGRAM is iTerm.app, or LC_TERMINAL is iTerm2"},
	{ID: "apple", Name: "Terminal", Known: "TERM_PROGRAM is Apple_Terminal"},
	{ID: "windows", Name: "Windows Terminal", Known: "WT_SESSION is set"},
	{ID: "tmux", Name: "tmux", Known: "TMUX is set"},
}

// Find returns the Terminal for id and whether it exists.
func Find(id string) (Terminal, bool) {
	for _, t := range Terminals {
		if t.ID == strings.ToLower(strings.TrimSpace(id)) {
			return t, true
		}
	}
	return Terminal{}, false
}

// editorOf returns the VS Code family editor ID from environment variables, or an empty string.
func editorOf(env func(string) string) string {
	askpass := strings.ToLower(env("VSCODE_GIT_ASKPASS_MAIN"))
	switch {
	case env("CURSOR_TRACE_ID") != "" || strings.Contains(askpass, "cursor"):
		return "cursor"
	case strings.Contains(askpass, "windsurf"):
		return "windsurf"
	case env("TERM_PROGRAM") == "vscode" || env("VSCODE_GIT_IPC_HANDLE") != "":
		switch {
		case strings.Contains(askpass, "insiders"):
			return "insiders"
		case strings.Contains(askpass, "codium"):
			return "vscodium"
		}
		return "vscode"
	}
	return ""
}

// outer detects the outer terminal emulator from environment variables before checking tmux.
func outer(env func(string) string) string {
	if editor := editorOf(env); editor != "" {
		return editor
	}
	program, term := env("TERM_PROGRAM"), env("TERM")
	switch {
	case program == "ghostty" || term == "xterm-ghostty" || env("GHOSTTY_RESOURCES_DIR") != "":
		return "ghostty"
	case env("KITTY_WINDOW_ID") != "" || term == "xterm-kitty":
		return "kitty"
	case program == "WezTerm" || env("WEZTERM_PANE") != "":
		return "wezterm"
	case env("ALACRITTY_WINDOW_ID") != "" || env("ALACRITTY_SOCKET") != "" || term == "alacritty":
		return "alacritty"
	case program == "iTerm.app" || env("LC_TERMINAL") == "iTerm2" || env("ITERM_SESSION_ID") != "":
		return "iterm2"
	case program == "Apple_Terminal":
		return "apple"
	case env("WT_SESSION") != "":
		return "windows"
	}
	return ""
}

// Detect returns the active terminals in setup order: outer terminal first, then tmux if active.
func Detect(sys System) []Terminal {
	var found []Terminal
	if id := outer(sys.Env); id != "" {
		t, _ := Find(id)
		found = append(found, t)
	}
	if sys.Env("TMUX") != "" {
		t, _ := Find("tmux")
		found = append(found, t)
	}
	return found
}

// Remote reports whether the current session is running over SSH.
func Remote(sys System) bool {
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if sys.Env(name) != "" {
			return true
		}
	}
	return false
}

// Setup plans the changes needed for t, refusing remote terminals (except tmux) and macOS terminals on other OSes.
func Setup(t Terminal, sys System) Plan {
	if refused, ok := elsewhere(t, sys); ok {
		return refused
	}
	switch {
	case editors()[t.ID] != "":
		return editorPlan(t, sys)
	case t.ID == "alacritty":
		return alacrittyPlan(t, sys)
	case t.ID == "wezterm":
		return weztermPlan(t, sys)
	case t.ID == "kitty", t.ID == "ghostty":
		return Plan{Terminal: t, Notes: []string{t.Name + " sends all required keys via the keyboard protocol."}}
	case t.ID == "iterm2":
		return itermPlan(t, sys)
	case t.ID == "apple":
		return applePlan(t, sys)
	case t.ID == "windows":
		return windowsTerminalPlan(t, sys)
	case t.ID == "tmux":
		return tmuxPlan(t, sys)
	}
	return Unknown()
}

// Undo plans reverting changes made by /terminal-setup for t.
func Undo(t Terminal, sys System) Plan {
	if refused, ok := elsewhere(t, sys); ok {
		return refused
	}
	if plan, ok := undoFor(t, sys); ok {
		return plan
	}
	switch t.ID {
	case "iterm2":
		return itermUndo(t, sys)
	case "apple":
		return Plan{Terminal: t, Notes: []string{"/terminal-setup never changes Terminal, so there is nothing to undo."}}
	case "kitty", "ghostty":
		return Plan{Terminal: t, Notes: []string{"/terminal-setup does not modify any " + t.Name + " settings."}}
	}
	return Unknown()
}

// elsewhere refuses setups for terminals with configuration on another host or OS.
func elsewhere(t Terminal, sys System) (Plan, bool) {
	switch {
	case Remote(sys) && t.ID != "tmux":
		return Plan{Terminal: t, Refused: t.Name + " runs on the local machine you connect from, so its settings are there, not here. Run " +
			"/terminal-setup in icebath on that machine."}, true
	case (t.ID == "iterm2" || t.ID == "apple") && sys.GOOS != "darwin":
		return Plan{Terminal: t, Refused: t.Name + " runs on macOS, so its settings are on that machine, not here."}, true
	}
	return Plan{}, false
}

// Unknown returns a refusal plan with fallback key hints for unrecognized terminals.
func Unknown() Plan {
	return Plan{Refused: "icebath does not know how to set up this terminal. If shift+enter sends the message, ctrl+j or alt+enter breaks a " +
		"line. If alt shortcuts type characters, turn on the terminal's option that makes Option or Alt send Meta."}
}
