package termsetup

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The first of the files that is there, otherwise the last, which the setup makes. With what it holds and why it could not be read
func firstThere(sys System, files ...string) (string, []byte, error) {
	for _, file := range files {
		data, err := read(sys, file)
		if err != nil || data != nil {
			return file, data, err
		}
	}
	return files[len(files)-1], nil, nil
}

// A block the setup adds at the end of a file of text, a blank line before it when the file holds something
func appended(before []byte, block []string) []byte {
	text := strings.TrimRight(string(before), "\n")
	if text != "" {
		text += "\n\n"
	}
	return []byte(text + strings.Join(block, "\n") + "\n")
}

// A key binding of Alacritty on Return with its modifiers, written inline, and the bindings written as one inline list
var (
	alacrittyReturn = regexp.MustCompile(`(?i)key\s*=\s*"(?:Return|Enter)"[^\n]*?mods\s*=\s*"([^"]*)"|mods\s*=\s*"([^"]*)"[^\n]*?key\s*=\s*"(?:Return|Enter)"`)
	alacrittyList   = regexp.MustCompile(`(?m)^\s*(?:keyboard\.)?bindings\s*=\s*\[`)
	tomlReturn      = regexp.MustCompile(`(?im)^\s*key\s*=\s*"(?:Return|Enter)"`)
	tomlMods        = regexp.MustCompile(`(?im)^\s*mods\s*=\s*"([^"]*)"`)
)

// The modifiers of each binding of Alacritty on Return as a table of its own, [[keyboard.bindings]] with key and mods on lines of their own
func alacrittyTables(content string) []string {
	var mods []string
	for _, table := range strings.Split(content, "[[keyboard.bindings]]")[1:] {
		if end := strings.Index(table, "\n["); end >= 0 {
			table = table[:end]
		}
		if found := tomlMods.FindStringSubmatch(table); found != nil && tomlReturn.MatchString(table) {
			mods = append(mods, found[1])
		}
	}
	return mods
}

// Setup of Alacritty, which reads alacritty.toml since 0.13: shift+enter and ctrl+enter as bindings sending the keyboard protocol's
// sequences, added at its end. Refused where the user bound either, where its bindings are one inline list a table of them can't join,
// and for the YAML file of the versions before, which the setup does not change but says what to add to
func alacrittyPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	dir := filepath.Join(configHome(sys), "alacritty")
	if sys.GOOS == "windows" {
		dir = filepath.Join(sys.Env("APPDATA"), "alacritty")
	}
	file := filepath.Join(dir, "alacritty.toml")
	before, err := read(sys, file)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "Alacritty sends every key the app needs.")
		return plan
	}
	plan.Missing = []string{"shift+enter", "ctrl+enter"}
	if before == nil {
		if yml, _ := read(sys, filepath.Join(dir, "alacritty.yml")); yml != nil {
			plan.Refused = "Your Alacritty reads alacritty.yml, which icebath does not change. Add these to its key_bindings: " +
				`{ key: Return, mods: Shift, chars: "\x1b[13;2u" } and { key: Return, mods: Control, chars: "\x1b[13;5u" }.`
			return plan
		}
	}
	var clash []string
	mods := alacrittyTables(string(before))
	for _, match := range alacrittyReturn.FindAllStringSubmatch(string(before), -1) {
		mods = append(mods, match[1]+match[2])
	}
	for _, held := range mods {
		switch held = strings.ToLower(held); {
		case strings.Contains(held, "shift"):
			clash = append(clash, "shift+enter")
		case strings.Contains(held, "control"):
			clash = append(clash, "ctrl+enter")
		}
	}
	if len(clash) > 0 {
		plan.Refused = "Your own bindings of " + strs.And(strs.Unique(clash)) + " in " + file + " are kept, so icebath wrote nothing. " +
			"Remove them, then run /terminal-setup again."
		return plan
	}
	if alacrittyList.Match(before) {
		plan.Refused = "The bindings of " + file + " are one list, which a table can't join, so icebath wrote nothing. Add to that list: " +
			`{ key = "Return", mods = "Shift", chars = "\u001B[13;2u" } and { key = "Return", mods = "Control", chars = "\u001B[13;5u" }.`
		return plan
	}
	block := marked("#",
		"[[keyboard.bindings]]", `key = "Return"`, `mods = "Shift"`, `chars = "\u001B[13;2u"`, "",
		"[[keyboard.bindings]]", `key = "Return"`, `mods = "Control"`, `chars = "\u001B[13;5u"`)
	plan.Changes = []Change{rewrite(file, before, appended(before, block), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "Alacritty reads its settings again as they change.")
	return plan
}

// Files WezTerm reads its settings from, in its order: the one its variable names, then the one in the home folder, then the one in the
// folder of settings
func weztermFiles(sys System) []string {
	var files []string
	if named := sys.Env("WEZTERM_CONFIG_FILE"); named != "" {
		files = append(files, named)
	}
	return append(files, underHome(sys, ".wezterm.lua"), filepath.Join(configHome(sys), "wezterm", "wezterm.lua"))
}

// The last line that hands back the settings, a name or a table opening
var (
	luaReturnName  = regexp.MustCompile(`(?m)^[ \t]*return[ \t]+([A-Za-z_][A-Za-z0-9_]*)[ \t]*$`)
	luaReturnTable = regexp.MustCompile(`(?m)^[ \t]*return[ \t]*\{[ \t]*$`)
	luaKitty       = regexp.MustCompile(`enable_kitty_keyboard\s*=\s*(true|false)`)
)

// Setup of WezTerm: its keyboard protocol turned on, which gives the app every key with its modifiers, set on the settings it hands back;
// a file made where there is none, refused where the user turned it off or where icebath can't tell where its settings are handed back
func weztermPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file, before, err := firstThere(sys, weztermFiles(sys)...)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	content := string(before)
	if found := luaKitty.FindStringSubmatch(content); found != nil {
		if found[1] == "true" {
			plan.Notes = append(plan.Notes, "WezTerm sends every key the app needs.")
			return plan
		}
		plan.Refused = file + " turns enable_kitty_keyboard off, which icebath leaves to you. With it on, WezTerm sends every key the app needs."
		return plan
	}
	plan.Missing = []string{"shift+enter", "ctrl+enter", "alt and ctrl with every key"}
	var after string
	if before == nil {
		after = strings.Join(append(append([]string{"local wezterm = require 'wezterm'", "local config = wezterm.config_builder()", ""},
			marked("--", "config.enable_kitty_keyboard = true")...), "", "return config"), "\n") + "\n"
	} else if at := luaReturnName.FindAllStringSubmatchIndex(content, -1); len(at) > 0 {
		last := at[len(at)-1]
		name := content[last[2]:last[3]]
		after = content[:last[0]] + strings.Join(marked("--", name+".enable_kitty_keyboard = true"), "\n") + "\n" + content[last[0]:]
	} else if at := luaReturnTable.FindAllStringIndex(content, -1); len(at) > 0 {
		last := at[len(at)-1]
		after = content[:last[1]] + "\n" + strings.Join(marked("  --", "  enable_kitty_keyboard = true,"), "\n") + content[last[1]:]
	} else {
		plan.Refused = "icebath can't find the returned config table in " + file + ", so it wrote nothing. Set enable_kitty_keyboard = true " +
			"on it yourself."
		return plan
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "WezTerm reads its settings again as they change.")
	return plan
}

// Files tmux reads its settings from: the one in the folder of settings when it is there, otherwise the one in the home folder
func tmuxFiles(sys System) []string {
	return []string{filepath.Join(configHome(sys), "tmux", "tmux.conf"), underHome(sys, ".tmux.conf")}
}

// A setting of tmux the setup turns on, set off by the user
var tmuxOff = regexp.MustCompile(`(?m)^\s*set(?:-option)?\s+(?:-[a-zA-Z]+\s+)*(extended-keys|allow-passthrough|focus-events|set-clipboard)\s+off\b`)

// Setup of tmux: its extended keys on and told the terminals outside it speak them, passthrough on so the clipboard and pictures reach the
// terminal, focus events on so the app knows when it is looked at, the clipboard on. Then tmux reads the file again where it runs. Refused
// where the user set one of them off
func tmuxPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file, before, err := firstThere(sys, tmuxFiles(sys)...)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "tmux passes every key, the clipboard and focus changes to the app.")
		return plan
	}
	if off := tmuxOff.FindAllStringSubmatch(string(before), -1); len(off) > 0 {
		var names []string
		for _, found := range off {
			names = append(names, found[1])
		}
		plan.Refused = file + " turns " + strs.And(strs.Unique(names)) + " off, and icebath does not override that, so it wrote nothing. With them on, " +
			"tmux passes every key, the clipboard and focus changes to the app."
		return plan
	}
	plan.Missing = []string{"shift+enter and the other keys with a modifier", "the clipboard and pictures through tmux", "focus changes"}
	block := marked("#", "set -s extended-keys on", "set -as terminal-features 'xterm*:extkeys'", "set -g allow-passthrough on",
		"set -g focus-events on", "set -s set-clipboard on")
	plan.Changes = []Change{rewrite(file, before, appended(before, block), sys.Now, plan.Missing)}
	if sys.Env("TMUX") != "" {
		plan.Changes = append(plan.Changes, Change{Run: []string{"tmux", "source-file", file}})
		plan.Notes = append(plan.Notes, "tmux reloads the file immediately. Existing windows keep their old keys until reopened.")
	} else {
		plan.Notes = append(plan.Notes, "tmux reads it as it starts.")
	}
	return plan
}

// Undo of tmux: what the setup added taken out, and tmux told to read the file again where it runs
func tmuxUndo(t Terminal, sys System) Plan {
	file, _, _ := firstThere(sys, tmuxFiles(sys)...)
	plan := undoFile(t, sys, file)
	if len(plan.Changes) > 0 && sys.Env("TMUX") != "" {
		plan.Changes = append(plan.Changes, Change{Run: []string{"tmux", "source-file", file}})
	}
	return plan
}

// Folders Windows Terminal keeps its settings in under the local application data of Windows, the one installed from the store first
var windowsTerminalFolders = [][]string{
	{"Packages", "Microsoft.WindowsTerminal_8wekyb3d8bbwe", "LocalState"},
	{"Packages", "Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe", "LocalState"},
	{"Microsoft", "Windows Terminal"},
}

// The settings file of Windows Terminal seen from WSL: the local application data of Windows asked of Windows itself and read through
// the drive WSL mounts. Empty when it can't be told
func windowsTerminalFile(sys System) string {
	said, err := sys.Ask("cmd.exe", "/c", "echo %LOCALAPPDATA%")
	said = strings.TrimSpace(said)
	if err != nil || len(said) < 3 || said[1] != ':' {
		return ""
	}
	local := "/mnt/" + strings.ToLower(said[:1]) + strings.ReplaceAll(said[2:], `\`, "/")
	var files []string
	for _, folder := range windowsTerminalFolders {
		files = append(files, filepath.Join(append([]string{local}, append(folder, "settings.json")...)...))
	}
	file, _, _ := firstThere(sys, files...)
	return file
}

// Setup of Windows Terminal: nothing on Windows itself, whose console hands icebath every key. From WSL its actions send the keyboard
// protocol's sequences of shift+enter and ctrl+enter, put into its settings.json on Windows. Refused where the user bound either
func windowsTerminalPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	if sys.GOOS == "windows" {
		plan.Notes = append(plan.Notes, "Windows Terminal already sends every key to icebath on Windows.")
		return plan
	}
	file := ""
	if sys.Env("WSL_DISTRO_NAME") != "" {
		file = windowsTerminalFile(sys)
	}
	if file == "" {
		plan.Refused = "The settings for Windows Terminal are on Windows, and icebath can't reach them from here. Add actions there that send " +
			`input "\u001b[13;2u" for shift+enter and "\u001b[13;5u" for ctrl+enter.`
		return plan
	}
	before, err := read(sys, file)
	if err != nil || before == nil {
		plan.Refused = file + " could not be read, so icebath wrote nothing."
		return plan
	}
	content := string(before)
	stripped := strings.TrimSpace(stripComments(content))
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(stripped), &settings) != nil {
		plan.Refused = file + " is not a valid settings file, so icebath did not change it."
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "Windows Terminal now sends every key that the app needs.")
		return plan
	}
	var clash []string
	for _, list := range []string{"actions", "keybindings"} {
		var entries []map[string]json.RawMessage
		json.Unmarshal(settings[list], &entries)
		for _, entry := range entries {
			if keys := text(entry["keys"]); keys != nil {
				switch strings.ToLower(strings.ReplaceAll(*keys, " ", "")) {
				case "shift+enter":
					clash = append(clash, "shift+enter")
				case "ctrl+enter":
					clash = append(clash, "ctrl+enter")
				}
			}
		}
	}
	if len(clash) > 0 {
		plan.Refused = "Your own actions on " + strs.And(strs.Unique(clash)) + " in " + file + " are kept, so icebath wrote nothing."
		return plan
	}
	plan.Missing = []string{"shift+enter", "ctrl+enter"}
	entries := []string{
		`{"command": {"action": "sendInput", "input": ` + encode(shiftEnter) + `}, "keys": "shift+enter"}`,
		`{"command": {"action": "sendInput", "input": ` + encode(ctrlEnter) + `}, "keys": "ctrl+enter"}`,
	}
	var after string
	if at := keyList(content, "actions"); at >= 0 {
		var held []json.RawMessage
		json.Unmarshal(settings["actions"], &held)
		after = content[:at+1] + entriesBlock(entries, len(held) > 0) + content[at+1:]
	} else if open := codeIndex(content, '{'); open >= 0 {
		after = content[:open+1] + "\n  \"actions\": [" + strings.ReplaceAll(entriesBlock(entries, false), "\n", "\n  ") + "\n  ]"
		if len(settings) > 0 {
			after += ","
		}
		after += content[open+1:]
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "The new settings apply automatically.")
	return plan
}

// Place of the opening bracket of the list a member of the outermost object holds, -1 when it has no such member
func keyList(content, name string) int {
	depth := 0
	for i := 0; i < len(content); {
		switch {
		case content[i] == '"':
			end := stringEnd(content, i)
			if depth == 1 && content[i:end] == `"`+name+`"` {
				rest := strings.TrimLeft(content[end:], " \t\r\n")
				if strings.HasPrefix(rest, ":") {
					if open := codeIndex(content[end:], '['); open >= 0 {
						return end + open
					}
				}
			}
			i = end
		case strings.HasPrefix(content[i:], "//"):
			eol := strings.IndexByte(content[i:], '\n')
			if eol < 0 {
				return -1
			}
			i += eol
		case strings.HasPrefix(content[i:], "/*"):
			end := strings.Index(content[i+2:], "*/")
			if end < 0 {
				return -1
			}
			i += end + 4
		default:
			switch content[i] {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
		}
	}
	return -1
}

// Undo of Windows Terminal: what the setup put into its settings.json taken out
func windowsTerminalUndo(t Terminal, sys System) Plan {
	if sys.GOOS == "windows" {
		return Plan{Terminal: t, Notes: []string{"/terminal-setup does not change Windows Terminal on Windows."}}
	}
	file := ""
	if sys.Env("WSL_DISTRO_NAME") != "" {
		file = windowsTerminalFile(sys)
	}
	if file == "" {
		return Plan{Terminal: t, Refused: "The settings for Windows Terminal are on Windows, and icebath can't reach them from here."}
	}
	return undoFile(t, sys, file)
}

// The files the setup changes for each terminal with files of text, for its undo
func undoFor(t Terminal, sys System) (Plan, bool) {
	switch {
	case editors[t.ID] != "":
		return editorUndo(t, sys), true
	case t.ID == "alacritty":
		dir := filepath.Join(configHome(sys), "alacritty")
		if sys.GOOS == "windows" {
			dir = filepath.Join(sys.Env("APPDATA"), "alacritty")
		}
		return undoFile(t, sys, filepath.Join(dir, "alacritty.toml")), true
	case t.ID == "wezterm":
		file, _, _ := firstThere(sys, weztermFiles(sys)...)
		return undoFile(t, sys, file), true
	case t.ID == "tmux":
		return tmuxUndo(t, sys), true
	case t.ID == "windows":
		return windowsTerminalUndo(t, sys), true
	}
	return Plan{}, false
}
