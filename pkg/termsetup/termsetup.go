package termsetup

import (
	"strings"
)

// Terminals the setup knows, each with how it is told to be the one the app runs in: alpha's editors of the VS Code family first, in its
// order, then the terminals beside them, then tmux, which runs inside another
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

// The terminal of the id, false for one the setup does not know
func Find(id string) (Terminal, bool) {
	for _, t := range Terminals {
		if t.ID == strings.ToLower(strings.TrimSpace(id)) {
			return t, true
		}
	}
	return Terminal{}, false
}

// The editor of the VS Code family the app runs in, alpha's way, empty outside one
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

// The terminal the app runs in, by what its environment says, empty for none known: an editor first, as alpha looks, then the others,
// whose variables stay set inside tmux where TERM_PROGRAM names tmux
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

// The terminals the app runs in: the one it shows in, then tmux where it runs inside tmux. None where the environment says of neither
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

// Whether the app runs over SSH, so a terminal's settings are on the computer the user connects from
func Remote(sys System) bool {
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if sys.Env(name) != "" {
			return true
		}
	}
	return false
}

// What the setup of a terminal changes, from what it reads. Refused over SSH for every terminal but tmux, whose settings are on the other
// computer, and for one of macOS elsewhere
func Setup(t Terminal, sys System) Plan {
	if refused, ok := elsewhere(t, sys); ok {
		return refused
	}
	switch {
	case editors[t.ID] != "":
		return editorPlan(t, sys)
	case t.ID == "alacritty":
		return alacrittyPlan(t, sys)
	case t.ID == "wezterm":
		return weztermPlan(t, sys)
	case t.ID == "kitty", t.ID == "ghostty":
		return Plan{Terminal: t, Notes: []string{t.Name + " sends every key the app needs: the app asks it for its keyboard protocol."}}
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

// What undoing the setup of a terminal changes: what the setup added taken out, the rest as the user has it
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
		return appleUndo(t, sys)
	case "kitty", "ghostty":
		return Plan{Terminal: t, Notes: []string{"/terminal-setup does not change any " + t.Name + " settings."}}
	}
	return Unknown()
}

// The refusal of a setup whose terminal's settings are not on this computer: over SSH, every one but tmux. One of macOS on another system
func elsewhere(t Terminal, sys System) (Plan, bool) {
	switch {
	case Remote(sys) && t.ID != "tmux":
		return Plan{Terminal: t, Refused: t.Name + " runs on the computer you connect from, so its settings are there, not here. Run " +
			"/terminal-setup in icebath on that computer."}, true
	case (t.ID == "iterm2" || t.ID == "apple") && sys.GOOS != "darwin":
		return Plan{Terminal: t, Refused: t.Name + " runs on macOS, so its settings are on that computer, not here."}, true
	}
	return Plan{}, false
}

// What is said of a terminal the setup does not know
func Unknown() Plan {
	return Plan{Refused: "icebath does not know how to set up this terminal. If shift+enter sends the message, ctrl+j or alt+enter breaks a " +
		"line. If alt shortcuts type characters, turn on the terminal's option that makes Option or Alt send Meta."}
}
