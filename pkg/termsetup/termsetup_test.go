package termsetup

import (
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"
)

// A computer of the test: files and variables in memory, programs answering from a table, nothing of the disk read or written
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

// Keybindings of a file as JSON reads them once the comments are out
func bindingsIn(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(stripComments(string(data))), &out); err != nil {
		t.Fatalf("the file does not read as a list: %v\n%s", err, data)
	}
	return out
}

func TestEditors(t *testing.T) {
	vscode, _ := Find("vscode")
	t.Run("a file made where there is none, alpha's five bindings", func(t *testing.T) {
		plan := Setup(vscode, system("linux", nil, nil, nil))
		if plan.Refused != "" || len(plan.Changes) != 1 {
			t.Fatalf("plan %+v", plan)
		}
		change := plan.Changes[0]
		if change.Path != "/home/u/.config/Code/User/keybindings.json" || change.Before != nil || change.Backup != "" {
			t.Fatalf("change %+v", change)
		}
		got := bindingsIn(t, change.After)
		want := []string{"shift+enter", "ctrl+enter", "cmd+enter", "cmd+z", "shift+cmd+z"}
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
	t.Run("the person's file keeps its comments and entries, a backup first, cmd+c first on macOS", func(t *testing.T) {
		file := "/home/u/Library/Application Support/Code/User/keybindings.json"
		mine := "// my keys\n[\n  {\"key\": \"ctrl+k\", \"command\": \"workbench.action.terminal.clear\"},\n]\n"
		plan := Setup(vscode, system("darwin", nil, map[string]string{file: mine}, nil))
		if len(plan.Changes) != 1 || plan.Changes[0].Path != file || plan.Changes[0].Backup != file+".backup.2026-12-01T10-04-05-006Z" {
			t.Fatalf("plan %+v", plan)
		}
		after := string(plan.Changes[0].After)
		got := bindingsIn(t, plan.Changes[0].After)
		if !strings.HasPrefix(after, "// my keys\n[") || len(got) != 7 || got[0]["key"] != "cmd+c" || got[6]["key"] != "ctrl+k" {
			t.Fatalf("wrote\n%s", after)
		}
		// Undo takes out exactly what was added
		undone := Undo(vscode, system("darwin", nil, map[string]string{file: after}, nil))
		if len(undone.Changes) != 1 || string(undone.Changes[0].After) != mine {
			t.Fatalf("undo wrote\n%s", undone.Changes[0].After)
		}
	})
	t.Run("a binding of the person's own on a key is never written over", func(t *testing.T) {
		file := "/home/u/.config/Cursor/User/keybindings.json"
		mine := `[{"key": "shift+enter", "command": "something.else", "when": "terminalFocus"}]`
		cursor, _ := Find("cursor")
		plan := Setup(cursor, system("linux", nil, map[string]string{file: mine}, nil))
		if !strings.Contains(plan.Refused, "shift+enter") || len(plan.Changes) != 0 {
			t.Fatalf("plan %+v", plan)
		}
	})
	t.Run("a terminal set up already needs nothing", func(t *testing.T) {
		file := "/home/u/.config/Code/User/keybindings.json"
		first := Setup(vscode, system("linux", nil, nil, nil))
		again := Setup(vscode, system("linux", nil, map[string]string{file: string(first.Changes[0].After)}, nil))
		if !again.Done() {
			t.Fatalf("plan %+v", again)
		}
	})
	t.Run("Windows keeps the settings under APPDATA, and none is no place", func(t *testing.T) {
		windsurf, _ := Find("windsurf")
		plan := Setup(windsurf, system("windows", map[string]string{"APPDATA": "/C/Users/u/AppData/Roaming"}, nil, nil))
		if len(plan.Changes) != 1 || plan.Changes[0].Path != "/C/Users/u/AppData/Roaming/Windsurf/User/keybindings.json" {
			t.Fatalf("plan %+v", plan)
		}
		if plan := Setup(windsurf, system("windows", nil, nil, nil)); plan.Refused == "" {
			t.Fatal("no APPDATA was no refusal")
		}
	})
	t.Run("over SSH the editor's settings are on the other computer", func(t *testing.T) {
		plan := Setup(vscode, system("linux", map[string]string{"SSH_CONNECTION": "1 2 3 4"}, nil, nil))
		if !strings.Contains(plan.Refused, "computer you connect from") || len(plan.Changes) != 0 {
			t.Fatalf("plan %+v", plan)
		}
	})
}

func TestOtherTerminals(t *testing.T) {
	find := func(id string) Terminal {
		term, _ := Find(id)
		return term
	}
	t.Run("tmux: its block at the end of its file, read again where it runs, refused where the person set one off", func(t *testing.T) {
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
	t.Run("Alacritty: two bindings appended, the person's own and the old YAML left alone", func(t *testing.T) {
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
	t.Run("WezTerm: its keyboard protocol on before the settings are handed back, the person's off kept", func(t *testing.T) {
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
	t.Run("kitty and Ghostty need nothing", func(t *testing.T) {
		for _, id := range []string{"kitty", "ghostty"} {
			if plan := Setup(find(id), system("linux", nil, nil, nil)); !plan.Done() {
				t.Fatalf("%s: %+v", id, plan)
			}
		}
	})
	t.Run("iTerm2: its key map through a copy of its preferences", func(t *testing.T) {
		plist := "/home/u/Library/Preferences/com.googlecode.iterm2.plist"
		plan := Setup(find("iterm2"), system("darwin", map[string]string{"TMPDIR": "/tmp/x"}, nil,
			map[string]string{plistBuddy + " -c Print :GlobalKeyMap " + plist: "Dict {}"}))
		copied := "/tmp/x/icebath-com.googlecode.iterm2.plist"
		if len(plan.Changes) != 4 || !slices.Equal(plan.Changes[0].Run, []string{"defaults", "export", itermApp, copied}) ||
			!slices.Equal(plan.Changes[1].Run, []string{plistBuddy, "-c", "Add :GlobalKeyMap:0xd-0x20000-0x24 dict", "-c",
				"Add :GlobalKeyMap:0xd-0x20000-0x24:Action integer 10", "-c", "Add :GlobalKeyMap:0xd-0x20000-0x24:Text string [13;2u", "-c",
				"Add :GlobalKeyMap:0xd-0x40000-0x24 dict", "-c", "Add :GlobalKeyMap:0xd-0x40000-0x24:Action integer 10", "-c",
				"Add :GlobalKeyMap:0xd-0x40000-0x24:Text string [13;5u", copied}) ||
			!slices.Equal(plan.Changes[2].Run, []string{"defaults", "import", itermApp, copied}) || plan.Changes[3].Path != copied {
			t.Fatalf("plan %+v", plan)
		}
		if elsewhere := Setup(find("iterm2"), system("linux", nil, nil, nil)); elsewhere.Refused == "" {
			t.Fatal("iTerm2 was set up off macOS")
		}
	})
	t.Run("Terminal: Option as Meta on its default profile, marked so undo turns off only that", func(t *testing.T) {
		plist := "/home/u/Library/Preferences/com.apple.Terminal.plist"
		asked := map[string]string{"defaults read com.apple.Terminal Default Window Settings": "Pro\n",
			plistBuddy + " -c Print :'Window Settings':'Pro':useOptionAsMetaKey " + plist: "false"}
		plan := Setup(find("apple"), system("darwin", nil, nil, asked))
		if len(plan.Changes) != 4 || !slices.Contains(plan.Changes[1].Run, "Set :'Window Settings':'Pro':useOptionAsMetaKey true") ||
			!slices.Contains(plan.Changes[1].Run, "Add :'Window Settings':'Pro':"+appleMark+" bool true") {
			t.Fatalf("plan %+v", plan)
		}
		if undone := Undo(find("apple"), system("darwin", nil, nil, asked)); len(undone.Changes) != 0 {
			t.Fatalf("undo of what the setup did not turn on: %+v", undone)
		}
	})
	t.Run("Windows Terminal: nothing on Windows, its actions from WSL", func(t *testing.T) {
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
	t.Run("the terminal in use is told by its environment, tmux after the one it runs in", func(t *testing.T) {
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
