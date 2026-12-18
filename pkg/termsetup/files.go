package termsetup

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// firstThere returns the first existing file from files along with its contents, or the last path if none exist.
func firstThere(sys System, files ...string) (string, []byte, error) {
	for _, file := range files {
		data, err := read(sys, file)
		if err != nil || data != nil {
			return file, data, err
		}
	}
	return files[len(files)-1], nil, nil
}

// appended appends block to before, separated by a blank line if before is non-empty.
func appended(before []byte, block []string) []byte {
	text := strings.TrimRight(string(before), "\n")
	if text != "" {
		text += "\n\n"
	}
	return []byte(text + strings.Join(block, "\n") + "\n")
}

// Regexes for inline and array-style Alacritty Return keybindings, compiled on first use.
var (
	alacrittyReturn = lazyRegexp(`(?i)key\s*=\s*"(?:Return|Enter)"[^\n]*?mods\s*=\s*"([^"]*)"|mods\s*=\s*"([^"]*)"[^\n]*?key\s*=\s*"(?:Return|Enter)"`)
	alacrittyList   = lazyRegexp(`(?m)^\s*(?:keyboard\.)?bindings\s*=\s*\[`)
	tomlReturn      = lazyRegexp(`(?im)^\s*key\s*=\s*"(?:Return|Enter)"`)
	tomlMods        = lazyRegexp(`(?im)^\s*mods\s*=\s*"([^"]*)"`)
)

// alacrittyTables returns the modifiers from each [[keyboard.bindings]] Return/Enter table.
func alacrittyTables(content string) []string {
	var mods []string
	modsLine, returnLine := tomlMods(), tomlReturn()
	for _, table := range strings.Split(content, "[[keyboard.bindings]]")[1:] {
		if end := strings.Index(table, "\n["); end >= 0 {
			table = table[:end]
		}
		if found := modsLine.FindStringSubmatch(table); found != nil && returnLine.MatchString(table) {
			mods = append(mods, found[1])
		}
	}
	return mods
}

// alacrittyPlan plans adding shift+enter and ctrl+enter bindings to alacritty.toml.
// It refuses if either key is already bound, if bindings use an inline list, or if only alacritty.yml exists.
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
		plan.Notes = append(plan.Notes, "Alacritty already sends all required keys.")
		return plan
	}
	plan.Missing = []string{"shift+enter", "ctrl+enter"}
	if before == nil {
		if yml, _ := read(sys, filepath.Join(dir, "alacritty.yml")); yml != nil {
			plan.Refused = "Your Alacritty uses alacritty.yml, which icebath does not modify. Add these entries to key_bindings: " +
				`{ key: Return, mods: Shift, chars: "\x1b[13;2u" } and { key: Return, mods: Control, chars: "\x1b[13;5u" }.`
			return plan
		}
	}
	var clash []string
	mods := alacrittyTables(string(before))
	for _, match := range alacrittyReturn().FindAllStringSubmatch(string(before), -1) {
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
		plan.Refused = "Your " + strs.And(strs.Unique(clash)) + " bindings in " + file + " are already configured, so icebath made no changes. " +
			"Remove them, then run /terminal-setup again."
		return plan
	}
	if alacrittyList().Match(before) {
		plan.Refused = "The bindings in " + file + " use an inline list instead of tables, so icebath made no changes. Add to that list: " +
			`{ key = "Return", mods = "Shift", chars = "\u001B[13;2u" } and { key = "Return", mods = "Control", chars = "\u001B[13;5u" }.`
		return plan
	}
	block := marked("#",
		"[[keyboard.bindings]]", `key = "Return"`, `mods = "Shift"`, `chars = "\u001B[13;2u"`, "",
		"[[keyboard.bindings]]", `key = "Return"`, `mods = "Control"`, `chars = "\u001B[13;5u"`)
	plan.Changes = []Change{rewrite(file, before, appended(before, block), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "Alacritty reloads its configuration automatically.")
	return plan
}

// weztermFiles returns candidate WezTerm config paths in lookup order.
func weztermFiles(sys System) []string {
	var files []string
	if named := sys.Env("WEZTERM_CONFIG_FILE"); named != "" {
		files = append(files, named)
	}
	return append(files, underHome(sys, ".wezterm.lua"), filepath.Join(configHome(sys), "wezterm", "wezterm.lua"))
}

// Regexes for WezTerm return statements and enable_kitty_keyboard, compiled on first use.
var (
	luaReturnName  = lazyRegexp(`(?m)^[ \t]*return[ \t]+([A-Za-z_][A-Za-z0-9_]*)[ \t]*$`)
	luaReturnTable = lazyRegexp(`(?m)^[ \t]*return[ \t]*\{[ \t]*$`)
	luaKitty       = lazyRegexp(`\benable_kitty_keyboard\s*=\s*(true|false)\b`)
)

// luaLongOpen checks whether s begins with a Lua long bracket "[=*[" and returns the closing delimiter "]=*]" and opener length.
func luaLongOpen(s string) (string, int) {
	if len(s) < 2 || s[0] != '[' {
		return "", 0
	}
	i := 1
	for i < len(s) && s[i] == '=' {
		i++
	}
	if i < len(s) && s[i] == '[' {
		return "]" + strings.Repeat("=", i-1) + "]", i + 1
	}
	return "", 0
}

// stripLuaComments replaces Lua comments and string bodies with spaces while keeping newlines and byte offsets intact.
func stripLuaComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); {
		switch {
		case src[i] == '\'' || src[i] == '"':
			quote := src[i]
			b.WriteByte(quote)
			i++
			for i < len(src) && src[i] != quote {
				if src[i] == '\\' && i+1 < len(src) {
					b.WriteByte(' ')
					if src[i+1] == '\n' {
						b.WriteByte('\n')
					} else {
						b.WriteByte(' ')
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
				i++
			}
			if i < len(src) {
				b.WriteByte(quote)
				i++
			}
		case strings.HasPrefix(src[i:], "--"):
			if close, n := luaLongOpen(src[i+2:]); n > 0 {
				start := i
				i += 2 + n
				if end := strings.Index(src[i:], close); end >= 0 {
					i += end + len(close)
				} else {
					i = len(src)
				}
				for j := start; j < i; j++ {
					if src[j] == '\n' {
						b.WriteByte('\n')
					} else {
						b.WriteByte(' ')
					}
				}
				continue
			}
			for i < len(src) && src[i] != '\n' {
				b.WriteByte(' ')
				i++
			}
		case src[i] == '[':
			if close, n := luaLongOpen(src[i:]); n > 0 {
				start := i
				i += n
				if end := strings.Index(src[i:], close); end >= 0 {
					i += end + len(close)
				} else {
					i = len(src)
				}
				for j := start; j < i; j++ {
					if src[j] == '\n' {
						b.WriteByte('\n')
					} else {
						b.WriteByte(' ')
					}
				}
				continue
			}
			b.WriteByte(src[i])
			i++
		default:
			b.WriteByte(src[i])
			i++
		}
	}
	return b.String()
}

// underWSL reports whether sys has WSL environment markers set.
func underWSL(sys System) bool {
	return sys.Env("WSL_DISTRO_NAME") != "" || sys.Env("WSL_INTEROP") != ""
}

// weztermPlan plans enabling enable_kitty_keyboard in WezTerm's config file.
func weztermPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file, before, err := firstThere(sys, weztermFiles(sys)...)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	content := string(before)
	stripped := stripLuaComments(content)
	if found := luaKitty().FindStringSubmatch(stripped); found != nil {
		if found[1] == "true" {
			plan.Notes = append(plan.Notes, "WezTerm already sends all required keys.")
			return plan
		}
		plan.Refused = file + " disables enable_kitty_keyboard, so icebath left it unchanged. Enable it for WezTerm to send all required keys."
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "WezTerm already sends all required keys.")
		return plan
	}
	plan.Missing = []string{"shift+enter", "ctrl+enter", "alt and ctrl with every key"}
	var after string
	if before == nil {
		after = strings.Join(append(append([]string{"local wezterm = require 'wezterm'", "local config = wezterm.config_builder()", ""},
			marked("--", "config.enable_kitty_keyboard = true")...), "", "return config"), "\n") + "\n"
	} else if at := luaReturnName().FindAllStringSubmatchIndex(stripped, -1); len(at) > 0 {
		last := at[len(at)-1]
		name := content[last[2]:last[3]]
		after = content[:last[0]] + strings.Join(marked("--", name+".enable_kitty_keyboard = true"), "\n") + "\n" + content[last[0]:]
	} else if at := luaReturnTable().FindAllStringIndex(stripped, -1); len(at) > 0 {
		last := at[len(at)-1]
		after = content[:last[1]] + "\n" + strings.Join(marked("  --", "  enable_kitty_keyboard = true,"), "\n") + content[last[1]:]
	} else {
		plan.Refused = "icebath could not find the returned config table in " + file + ", so it made no changes. Set enable_kitty_keyboard = true " +
			"manually."
		return plan
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "WezTerm reloads its configuration automatically.")
	return plan
}

// tmuxFiles returns candidate tmux config paths in lookup order.
func tmuxFiles(sys System) []string {
	return []string{filepath.Join(configHome(sys), "tmux", "tmux.conf"), underHome(sys, ".tmux.conf")}
}

// tmuxOff matches user-disabled tmux options that /terminal-setup needs enabled, compiled on first use.
var tmuxOff = lazyRegexp(`(?m)^\s*set(?:-option)?\s+(?:-[a-zA-Z]+\s+)*(extended-keys|allow-passthrough|focus-events|set-clipboard)\s+off\b`)

// tmuxPlan plans enabling extended keys, passthrough, focus events, and clipboard support in tmux,
// and reloads the config if running inside tmux.
func tmuxPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file, before, err := firstThere(sys, tmuxFiles(sys)...)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "tmux already forwards all required keys, clipboard data, and focus changes.")
		return plan
	}
	if off := tmuxOff().FindAllStringSubmatch(string(before), -1); len(off) > 0 {
		var names []string
		for _, found := range off {
			names = append(names, found[1])
		}
		plan.Refused = file + " disables " + strs.And(strs.Unique(names)) + ", so icebath made no changes. Enabling them lets " +
			"tmux forward all required keys, clipboard data, and focus changes."
		return plan
	}
	plan.Missing = []string{"shift+enter and modified keys", "clipboard and images through tmux", "focus changes"}
	block := marked("#", "set -s extended-keys on", "set -as terminal-features 'xterm*:extkeys'", "set -g allow-passthrough on",
		"set -g focus-events on", "set -s set-clipboard on")
	plan.Changes = []Change{rewrite(file, before, appended(before, block), sys.Now, plan.Missing)}
	if sys.Env("TMUX") != "" {
		plan.Changes = append(plan.Changes, Change{Run: []string{"tmux", "source-file", file}})
		plan.Notes = append(plan.Notes, "tmux reloads the file immediately. Reopen existing windows to use the new keys.")
	} else {
		plan.Notes = append(plan.Notes, "tmux loads the updated config on startup.")
	}
	return plan
}

// tmuxUndo plans removing the /terminal-setup block and reloading the config if inside tmux.
func tmuxUndo(t Terminal, sys System) Plan {
	file, _, _ := firstThere(sys, tmuxFiles(sys)...)
	plan := undoFile(t, sys, file)
	if len(plan.Changes) > 0 && sys.Env("TMUX") != "" {
		plan.Changes = append(plan.Changes, Change{Run: []string{"tmux", "source-file", file}})
	}
	return plan
}

// windowsTerminalFolders lists Windows Terminal settings directories under LOCALAPPDATA, Store install first.
var windowsTerminalFolders = [][]string{
	{"Packages", "Microsoft.WindowsTerminal_8wekyb3d8bbwe", "LocalState"},
	{"Packages", "Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe", "LocalState"},
	{"Microsoft", "Windows Terminal"},
}

// windowsTerminalFile returns the Windows Terminal settings.json path accessible from WSL, or an empty string.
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

// windowsTerminalPlan plans adding shift+enter and ctrl+enter actions to Windows Terminal settings.json under WSL.
func windowsTerminalPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	if sys.GOOS == "windows" {
		plan.Notes = append(plan.Notes, "Windows Terminal already sends all required keys on Windows.")
		return plan
	}
	file := ""
	if underWSL(sys) {
		file = windowsTerminalFile(sys)
	}
	if file == "" {
		plan.Refused = "Windows Terminal settings are on the Windows host and cannot be reached from here. Add actions sending " +
			`input "\u001b[13;2u" for shift+enter and "\u001b[13;5u" for ctrl+enter.`
		return plan
	}
	before, err := read(sys, file)
	if err != nil || before == nil {
		plan.Refused = file + " could not be read, so icebath made no changes."
		return plan
	}
	content := string(before)
	stripped := strings.TrimSpace(stripComments(content))
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(stripped), &settings) != nil {
		plan.Refused = file + " is not a valid settings file, so icebath did not modify it."
		return plan
	}
	if holds(before) {
		plan.Notes = append(plan.Notes, "Windows Terminal already sends all required keys.")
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
		plan.Refused = "Your actions for " + strs.And(strs.Unique(clash)) + " in " + file + " already exist, so icebath made no changes."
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

// keyList returns the index of the opening '[' for top-level JSON array member name, or -1 if absent.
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

// windowsTerminalUndo plans removing the /terminal-setup block from Windows Terminal settings.json.
func windowsTerminalUndo(t Terminal, sys System) Plan {
	if sys.GOOS == "windows" {
		return Plan{Terminal: t, Notes: []string{"/terminal-setup does not modify Windows Terminal on Windows."}}
	}
	file := ""
	if underWSL(sys) {
		file = windowsTerminalFile(sys)
	}
	if file == "" {
		return Plan{Terminal: t, Refused: "Windows Terminal settings are on the Windows host and cannot be reached from here."}
	}
	return undoFile(t, sys, file)
}

// undoFor returns the undo plan for file-based terminal configurations.
func undoFor(t Terminal, sys System) (Plan, bool) {
	switch {
	case editors()[t.ID] != "":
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
