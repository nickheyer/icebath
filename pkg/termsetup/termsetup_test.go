package termsetup

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// system returns an in-memory System backed by fixed env, file, and command tables.
func system(goos string, env map[string]string, files map[string]string, asked map[string]string) System {
	return System{
		GOOS: goos,
		Env:  func(name string) string { return env[name] },
		Home: "/home/u",
		Now:  time.Date(2026, 12, 1, 10, 4, 5, 6_000_000, time.UTC),
		Read: func(path string) ([]byte, error) {
			if data, ok := files[path]; ok {
				return []byte(data), nil
			}
			return nil, fs.ErrNotExist
		},
		Ask: func(argv ...string) (string, error) {
			if said, ok := asked[strings.Join(argv, " ")]; ok {
				return said, nil
			}
			return "", errors.New("no such entry")
		},
	}
}

// bindingsIn parses JSONC keybindings data after stripping comments.
func bindingsIn(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(stripComments(string(data))), &out); err != nil {
		t.Fatalf("failed to parse keybindings array: %v\n%s", err, data)
	}
	return out
}

func TestEditors(t *testing.T) {
	vscode, _ := Find("vscode")
	t.Run("creates file with two bindings when missing", func(t *testing.T) {
		plan := Setup(vscode, system("linux", nil, nil, nil))
		if plan.Refused != "" || len(plan.Changes) != 1 {
			t.Fatalf("plan %+v", plan)
		}
		change := plan.Changes[0]
		if change.Path != "/home/u/.config/Code/User/keybindings.json" || change.Before != nil || change.Backup != "" {
			t.Fatalf("change %+v", change)
		}
		got := bindingsIn(t, change.After)
		want := []string{"shift+enter", "ctrl+enter"}
		if len(got) != len(want) || !slices.Equal(plan.Missing, want) {
			t.Fatalf("wrote %v, missing %v", got, plan.Missing)
		}
		for i, key := range want {
			args, _ := got[i]["args"].(map[string]any)
			if got[i]["key"] != key || got[i]["command"] != sendSequence || got[i]["when"] != "terminalFocus" || args["text"] == "" {
				t.Fatalf("binding %d is %v", i, got[i])
			}
		}
		if got[0]["args"].(map[string]any)["text"] != "\x1b[13;2u" {
			t.Fatalf("shift+enter sends %q", got[0]["args"])
		}
	})
	t.Run("preserves comments and entries, creates backup, skips cmd on macOS", func(t *testing.T) {
		file := "/home/u/Library/Application Support/Code/User/keybindings.json"
		mine := "// my keys\n[\n  {\"key\": \"ctrl+k\", \"command\": \"workbench.action.terminal.clear\"},\n]\n"
		plan := Setup(vscode, system("darwin", nil, map[string]string{file: mine}, nil))
		if len(plan.Changes) != 1 || plan.Changes[0].Path != file || plan.Changes[0].Backup != file+".backup.2026-12-01T10-04-05-006Z" {
			t.Fatalf("plan %+v", plan)
		}
		after := string(plan.Changes[0].After)
		got := bindingsIn(t, plan.Changes[0].After)
		if !strings.HasPrefix(after, "// my keys\n[") || len(got) != 3 || got[0]["key"] != "shift+enter" || got[2]["key"] != "ctrl+k" {
			t.Fatalf("wrote\n%s", after)
		}
		// Undo removes only added entries.
		undone := Undo(vscode, system("darwin", nil, map[string]string{file: after}, nil))
		if len(undone.Changes) != 1 || string(undone.Changes[0].After) != mine {
			t.Fatalf("undo wrote\n%s", undone.Changes[0].After)
		}
	})
	t.Run("refuses to overwrite existing user binding", func(t *testing.T) {
		file := "/home/u/.config/Cursor/User/keybindings.json"
		mine := `[{"key": "shift+enter", "command": "something.else", "when": "terminalFocus"}]`
		cursor, _ := Find("cursor")
		plan := Setup(cursor, system("linux", nil, map[string]string{file: mine}, nil))
		if !strings.Contains(plan.Refused, "shift+enter") || len(plan.Changes) != 0 {
			t.Fatalf("plan %+v", plan)
		}
	})
	t.Run("already configured terminal needs no changes", func(t *testing.T) {
		file := "/home/u/.config/Code/User/keybindings.json"
		first := Setup(vscode, system("linux", nil, nil, nil))
		again := Setup(vscode, system("linux", nil, map[string]string{file: string(first.Changes[0].After)}, nil))
		if !again.Done() {
			t.Fatalf("plan %+v", again)
		}
	})
	t.Run("Windows uses APPDATA and refuses if unset", func(t *testing.T) {
		windsurf, _ := Find("windsurf")
		plan := Setup(windsurf, system("windows", map[string]string{"APPDATA": "/C/Users/u/AppData/Roaming"}, nil, nil))
		if len(plan.Changes) != 1 || plan.Changes[0].Path != "/C/Users/u/AppData/Roaming/Windsurf/User/keybindings.json" {
			t.Fatalf("plan %+v", plan)
		}
		if plan := Setup(windsurf, system("windows", nil, nil, nil)); plan.Refused == "" {
			t.Fatal("expected refusal when APPDATA is unset")
		}
	})
	t.Run("refuses over SSH", func(t *testing.T) {
		plan := Setup(vscode, system("linux", map[string]string{"SSH_CONNECTION": "1 2 3 4"}, nil, nil))
		if !strings.Contains(plan.Refused, "local machine you connect from") || len(plan.Changes) != 0 {
			t.Fatalf("plan %+v", plan)
		}
	})
	t.Run("cmd+c cleanup removes only icebath override and keeps user bindings", func(t *testing.T) {
		file := "/home/u/Library/Application Support/Code/User/keybindings.json"
		legacyAndCustom := strings.Join([]string{
			`[`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus && terminalTextSelected", "args": {"text": "\u001b[99;13u"}},`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus", "args": {"text": "\u0003"}},`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus && terminalTextSelected", "args": {"text": "\u0003"}},`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus && terminalTextSelected"}`,
			`]`,
			"",
		}, "\n")
		plan := Setup(vscode, system("darwin", nil, map[string]string{file: legacyAndCustom}, nil))
		if plan.Refused != "" || len(plan.Changes) != 1 {
			t.Fatalf("setup plan %+v", plan)
		}
		got := bindingsIn(t, plan.Changes[0].After)
		// 2 new icebath bindings (shift+enter, ctrl+enter) + 3 hand-written cmd+c bindings preserved.
		if len(got) != 5 {
			t.Fatalf("expected 5 bindings after setup, got %d:\n%s", len(got), plan.Changes[0].After)
		}
		for _, b := range got {
			if args, _ := b["args"].(map[string]any); args != nil && args["text"] == legacyCopyKey {
				t.Fatalf("cmd+c override was not removed:\n%s", plan.Changes[0].After)
			}
		}
		// Undo removes only icebath's marked bindings and any unmarked cmd+c override, keeping all 3 hand-written ones.
		undone := Undo(vscode, system("darwin", nil, map[string]string{file: string(plan.Changes[0].After)}, nil))
		if len(undone.Changes) != 1 {
			t.Fatalf("undo plan %+v", undone)
		}
		afterUndo := bindingsIn(t, undone.Changes[0].After)
		if len(afterUndo) != 3 {
			t.Fatalf("expected 3 hand-written cmd+c bindings preserved after undo, got %d:\n%s", len(afterUndo), undone.Changes[0].After)
		}
		// Undo on a file with ONLY hand-written cmd+c bindings does nothing.
		customOnly := strings.Join([]string{
			`[`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus", "args": {"text": "\u0003"}},`,
			`  {"key": "cmd+c", "command": "workbench.action.terminal.sendSequence", "when": "terminalFocus && terminalTextSelected", "args": {"text": "\u0003"}}`,
			`]`,
			"",
		}, "\n")
		untouched := Undo(vscode, system("darwin", nil, map[string]string{file: customOnly}, nil))
		if len(untouched.Changes) != 0 {
			t.Fatalf("undo should not modify hand-written cmd+c bindings: %+v", untouched)
		}
	})
}

func TestOtherTerminals(t *testing.T) {
	find := func(id string) Terminal {
		term, _ := Find(id)
		return term
	}
	t.Run("tmux appends config, reloads when active, refuses disabled options", func(t *testing.T) {
		plan := Setup(find("tmux"), system("linux", map[string]string{"TMUX": "/tmp/tmux-1/default,1,0", "SSH_TTY": "/dev/pts/1"},
			map[string]string{"/home/u/.tmux.conf": "set -g mouse on\n"}, nil))
		if len(plan.Changes) != 2 || plan.Changes[0].Path != "/home/u/.tmux.conf" ||
			!slices.Equal(plan.Changes[1].Run, []string{"tmux", "source-file", "/home/u/.tmux.conf"}) {
			t.Fatalf("plan %+v", plan)
		}
		after := string(plan.Changes[0].After)
		for _, line := range []string{"set -g mouse on\n\n# " + beginMark, "set -s extended-keys on", "set -as terminal-features 'xterm*:extkeys'",
			"set -g allow-passthrough on", "set -g focus-events on", "set -s set-clipboard on", "# " + endMark + "\n"} {
			if !strings.Contains(after, line) {
				t.Fatalf("%q is not in\n%s", line, after)
			}
		}
		undone := Undo(find("tmux"), system("linux", nil, map[string]string{"/home/u/.tmux.conf": after}, nil))
		if len(undone.Changes) != 1 || string(undone.Changes[0].After) != "set -g mouse on\n\n" {
			t.Fatalf("undo wrote %q", undone.Changes[0].After)
		}
		off := Setup(find("tmux"), system("linux", nil, map[string]string{"/home/u/.config/tmux/tmux.conf": "set -g focus-events off\n"}, nil))
		if !strings.Contains(off.Refused, "focus-events") || len(off.Changes) != 0 {
			t.Fatalf("plan %+v", off)
		}
	})
	t.Run("Alacritty appends bindings and leaves user config and YAML untouched", func(t *testing.T) {
		plan := Setup(find("alacritty"), system("linux", nil, map[string]string{"/home/u/.config/alacritty/alacritty.toml": "[font]\nsize = 12\n"}, nil))
		if len(plan.Changes) != 1 || !strings.Contains(string(plan.Changes[0].After), "[font]\nsize = 12\n\n# "+beginMark+"\n[[keyboard.bindings]]\n"+
			"key = \"Return\"\nmods = \"Shift\"\nchars = \"\\u001B[13;2u\"\n") {
			t.Fatalf("plan %+v", plan)
		}
		mine := "[[keyboard.bindings]]\nkey = \"Return\"\nmods = \"Shift\"\nchars = \"x\"\n"
		if own := Setup(find("alacritty"), system("linux", nil, map[string]string{"/home/u/.config/alacritty/alacritty.toml": mine}, nil)); !strings.Contains(own.Refused, "shift+enter") {
			t.Fatalf("plan %+v", own)
		}
		if old := Setup(find("alacritty"), system("linux", nil, map[string]string{"/home/u/.config/alacritty/alacritty.yml": "font: {}\n"}, nil)); !strings.Contains(old.Refused, "alacritty.yml") {
			t.Fatalf("plan %+v", old)
		}
	})
	t.Run("WezTerm enables kitty keyboard before return and respects disabled setting", func(t *testing.T) {
		file := "/home/u/.wezterm.lua"
		mine := "local wezterm = require 'wezterm'\nlocal c = wezterm.config_builder()\nc.font_size = 13\nreturn c\n"
		plan := Setup(find("wezterm"), system("linux", nil, map[string]string{file: mine}, nil))
		want := "local wezterm = require 'wezterm'\nlocal c = wezterm.config_builder()\nc.font_size = 13\n-- " + beginMark +
			"\nc.enable_kitty_keyboard = true\n-- " + endMark + "\nreturn c\n"
		if len(plan.Changes) != 1 || plan.Changes[0].Path != file || string(plan.Changes[0].After) != want {
			t.Fatalf("plan %+v", plan)
		}
		if off := Setup(find("wezterm"), system("linux", nil, map[string]string{file: "return { enable_kitty_keyboard = false }\n"}, nil)); off.Refused == "" {
			t.Fatalf("plan %+v", off)
		}
	})
	t.Run("WezTerm ignores commented return statements and keeps offsets aligned", func(t *testing.T) {
		file := "/home/u/.wezterm.lua"
		wez := find("wezterm")
		mine := strings.Join([]string{
			"-- c.enable_kitty_keyboard = true",
			"local wezterm = require 'wezterm'",
			"local c = wezterm.config_builder()",
			"return c",
			"--[[",
			"return config",
			"]]",
			"--[[ return config ]]",
			"",
		}, "\n")
		plan := Setup(wez, system("linux", nil, map[string]string{file: mine}, nil))
		if plan.Refused != "" || len(plan.Changes) != 1 {
			t.Fatalf("plan %+v", plan)
		}
		after := string(plan.Changes[0].After)
		want := strings.Join([]string{
			"-- c.enable_kitty_keyboard = true",
			"local wezterm = require 'wezterm'",
			"local c = wezterm.config_builder()",
			"-- " + beginMark,
			"c.enable_kitty_keyboard = true",
			"-- " + endMark,
			"return c",
			"--[[",
			"return config",
			"]]",
			"--[[ return config ]]",
			"",
		}, "\n")
		if after != want {
			t.Fatalf("got:\n%s\nwant:\n%s", after, want)
		}
		if count := strings.Count(after, beginMark); count != 1 {
			t.Fatalf("expected 1 setup block, got %d:\n%s", count, after)
		}
		again := Setup(wez, system("linux", nil, map[string]string{file: after}, nil))
		if !again.Done() {
			t.Fatalf("second setup should be done: %+v", again)
		}
		undone := Undo(wez, system("linux", nil, map[string]string{file: after}, nil))
		if len(undone.Changes) != 1 || string(undone.Changes[0].After) != mine {
			t.Fatalf("undo wrote:\n%s\nwant:\n%s", undone.Changes[0].After, mine)
		}

		tableSrc := "return {\n  font_size = 13,\n}\n--[[\nreturn {\n}\n]]\n"
		tablePlan := Setup(wez, system("linux", nil, map[string]string{file: tableSrc}, nil))
		if tablePlan.Refused != "" || len(tablePlan.Changes) != 1 {
			t.Fatalf("table plan %+v", tablePlan)
		}
		wantTable := "return {\n  -- " + beginMark + "\n  enable_kitty_keyboard = true,\n  -- " + endMark + "\n  font_size = 13,\n}\n--[[\nreturn {\n}\n]]\n"
		if got := string(tablePlan.Changes[0].After); got != wantTable {
			t.Fatalf("table got:\n%s\nwant:\n%s", got, wantTable)
		}

		longStrSrc := "local c = {}\nreturn c\n-- example:\nlocal doc = [[\nreturn fake\n]]\n"
		longPlan := Setup(wez, system("linux", nil, map[string]string{file: longStrSrc}, nil))
		if longPlan.Refused != "" || len(longPlan.Changes) != 1 {
			t.Fatalf("long string plan %+v", longPlan)
		}
		wantLong := "local c = {}\n-- " + beginMark + "\nc.enable_kitty_keyboard = true\n-- " + endMark + "\nreturn c\n-- example:\nlocal doc = [[\nreturn fake\n]]\n"
		if got := string(longPlan.Changes[0].After); got != wantLong {
			t.Fatalf("long string got:\n%s\nwant:\n%s", got, wantLong)
		}

		markedOnly := "-- " + beginMark + "\n-- commented out\n-- " + endMark + "\nreturn c\n"
		held := Setup(wez, system("linux", nil, map[string]string{file: markedOnly}, nil))
		if !held.Done() {
			t.Fatalf("existing marker should prevent a second block: %+v", held)
		}
	})
	t.Run("stripLuaComments preserves byte length and newlines", func(t *testing.T) {
		samples := []string{
			"-- line comment\nreturn c\n",
			"--[[ block\ncomment ]]\nreturn c",
			"--[==[ nested ]] still comment ]==]\nreturn c",
			"--[[ unclosed\ncomment",
			"local s = \"a\\nb\\\nc\"\nreturn c",
			"local s = 'x\\'y'\nlocal t = [=[multi\nline]=]\nreturn c",
		}
		for _, src := range samples {
			got := stripLuaComments(src)
			if len(got) != len(src) {
				t.Errorf("length mismatch for %q: got %d, want %d", src, len(got), len(src))
			}
			if strings.Count(got, "\n") != strings.Count(src, "\n") {
				t.Errorf("newline count mismatch for %q: got %d, want %d", src, strings.Count(got, "\n"), strings.Count(src, "\n"))
			}
		}
	})
	t.Run("kitty and Ghostty require no changes", func(t *testing.T) {
		for _, id := range []string{"kitty", "ghostty"} {
			if plan := Setup(find(id), system("linux", nil, nil, nil)); !plan.Done() {
				t.Fatalf("%s: %+v", id, plan)
			}
		}
	})
	t.Run("iTerm2 updates key map via backed-up plist copy", func(t *testing.T) {
		plist := "/home/u/Library/Preferences/com.googlecode.iterm2.plist"
		backup := plist + ".backup.2026-12-01T10-04-05-006Z"
		plan := Setup(find("iterm2"), system("darwin", map[string]string{"TMPDIR": "/tmp/x"}, nil,
			map[string]string{plistBuddy + " -c Print :GlobalKeyMap " + plist: "Dict {}"}))
		if len(plan.Changes) != 5 || len(plan.Changes[1].Run) != 4 {
			t.Fatalf("plan %+v", plan)
		}
		copied := plan.Changes[1].Run[3]
		if !strings.HasPrefix(copied, "/tmp/x/icebath-"+itermApp+"-") || !strings.HasSuffix(copied, ".plist") ||
			len(copied) <= len("/tmp/x/icebath-"+itermApp+"-.plist") {
			t.Fatalf("unexpected temp plist path %q", copied)
		}
		if !slices.Equal(plan.Changes[0].Run, []string{"defaults", "export", itermApp, backup}) ||
			!slices.Equal(plan.Changes[1].Run, []string{"defaults", "export", itermApp, copied}) ||
			!slices.Equal(plan.Changes[2].Run, []string{plistBuddy, "-c", "Add :GlobalKeyMap:0xd-0x20000-0x24 dict", "-c",
				"Add :GlobalKeyMap:0xd-0x20000-0x24:Action integer 10", "-c", "Add :GlobalKeyMap:0xd-0x20000-0x24:Text string [13;2u", "-c",
				"Add :GlobalKeyMap:0xd-0x40000-0x24 dict", "-c", "Add :GlobalKeyMap:0xd-0x40000-0x24:Action integer 10", "-c",
				"Add :GlobalKeyMap:0xd-0x40000-0x24:Text string [13;5u", copied}) ||
			!slices.Equal(plan.Changes[3].Run, []string{"defaults", "import", itermApp, copied}) || plan.Changes[3].Backup != backup ||
			plan.Changes[4].Path != copied || !plan.Changes[4].Cleanup {
			t.Fatalf("plan %+v", plan)
		}
		if elsewhere := Setup(find("iterm2"), system("linux", nil, nil, nil)); elsewhere.Refused == "" {
			t.Fatal("expected refusal for iTerm2 outside macOS")
		}
	})
	t.Run("Terminal never mutates global default profile Option as Meta", func(t *testing.T) {
		plist := "/home/u/Library/Preferences/com.apple.Terminal.plist"
		asked := map[string]string{"defaults read com.apple.Terminal Default Window Settings": "Pro\n",
			plistBuddy + " -c Print :'Window Settings':'Pro':useOptionAsMetaKey " + plist: "false"}
		plan := Setup(find("apple"), system("darwin", nil, nil, asked))
		if len(plan.Changes) != 0 || len(plan.Notes) == 0 || !strings.Contains(plan.Notes[0], "useOptionAsMetaKey") {
			t.Fatalf("plan %+v", plan)
		}
		if undone := Undo(find("apple"), system("darwin", nil, nil, asked)); len(undone.Changes) != 0 {
			t.Fatalf("unexpected undo changes: %+v", undone)
		}
	})
	t.Run("Windows Terminal needs no changes on Windows and updates actions from WSL", func(t *testing.T) {
		if plan := Setup(find("windows"), system("windows", nil, nil, nil)); !plan.Done() {
			t.Fatalf("plan %+v", plan)
		}
		file := "/mnt/c/Users/u/AppData/Local/Packages/Microsoft.WindowsTerminal_8wekyb3d8bbwe/LocalState/settings.json"
		mine := "{\n  // mine\n  \"actions\": [\n    {\"command\": \"copy\", \"keys\": \"ctrl+c\"}\n  ],\n  \"profiles\": {}\n}\n"
		plan := Setup(find("windows"), system("linux", map[string]string{"WSL_DISTRO_NAME": "Ubuntu"}, map[string]string{file: mine},
			map[string]string{"cmd.exe /c echo %LOCALAPPDATA%": "C:\\Users\\u\\AppData\\Local\r\n"}))
		if len(plan.Changes) != 1 || plan.Changes[0].Path != file {
			t.Fatalf("plan %+v", plan)
		}
		var settings struct {
			Actions []map[string]any `json:"actions"`
		}
		if err := json.Unmarshal([]byte(stripComments(string(plan.Changes[0].After))), &settings); err != nil || len(settings.Actions) != 3 ||
			settings.Actions[0]["keys"] != "shift+enter" || settings.Actions[2]["keys"] != "ctrl+c" {
			t.Fatalf("wrote %v %v\n%s", settings, err, plan.Changes[0].After)
		}
	})
	t.Run("Detect identifies terminal from env and appends tmux", func(t *testing.T) {
		for _, step := range []struct {
			env  map[string]string
			want []string
		}{
			{map[string]string{"TERM_PROGRAM": "vscode"}, []string{"vscode"}},
			{map[string]string{"TERM_PROGRAM": "vscode", "VSCODE_GIT_ASKPASS_MAIN": "/x/Cursor.app/askpass.js"}, []string{"cursor"}},
			{map[string]string{"TERM_PROGRAM": "tmux", "TMUX": "x", "KITTY_WINDOW_ID": "1"}, []string{"kitty", "tmux"}},
			{map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, []string{"apple"}},
			{map[string]string{"WT_SESSION": "x"}, []string{"windows"}},
			{map[string]string{"TERM": "xterm-256color"}, nil},
		} {
			var got []string
			for _, term := range Detect(system("linux", step.env, nil, nil)) {
				got = append(got, term.ID)
			}
			if !slices.Equal(got, step.want) {
				t.Errorf("%v: %v, want %v", step.env, got, step.want)
			}
		}
	})
}

// TestApplyRunsCleanupOnFailure verifies that trailing Cleanup removals still run when an earlier change fails.
func TestApplyRunsCleanupOnFailure(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, "temp.plist")
	if err := os.WriteFile(temp, []byte("temp"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "kept.plist")
	if err := os.WriteFile(kept, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := Plan{Changes: []Change{
		{Run: []string{filepath.Join(dir, "missing-command")}},
		{Path: kept},
		{Path: temp, Cleanup: true},
	}}
	if err := Apply(context.Background(), plan); err == nil {
		t.Fatal("expected Apply to fail on missing command")
	}
	if _, err := os.Stat(temp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected Cleanup file to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("expected non-cleanup file to remain untouched, stat err = %v", err)
	}
}
