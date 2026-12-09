package tty

import (
	"encoding/base64"
	"strings"
	"testing"
)

// env returns a getenv function that reads the given name and value pairs.
func env(vars ...string) func(string) string {
	return func(name string) string {
		for i := 0; i+1 < len(vars); i += 2 {
			if vars[i] == name {
				return vars[i+1]
			}
		}
		return ""
	}
}

// TestTheSequencesOfANotification checks the notification sequences. Like alpha, every unrecognized terminal gets OSC 9 with control
// characters stripped, and Warp also gets the OSC 777 agent payload when Warp renders it. The test also covers OSC 777 notify and kitty
// OSC 99 for the terminals that take them, no sequence for a terminal without notifications, wrapping for tmux, and a hostile title made
// harmless in each form.
func TestTheSequencesOfANotification(t *testing.T) {
	hostile := Note{Title: "done\x1b]0;owned\x07; rm -rf ~\x9b31m", Body: "The reply is ready.\nok\x00", Event: "stop", Session: "s1",
		Folder: "/home/ann/work", ID: "n1"}
	for name, c := range map[string]struct {
		env  func(string) string
		form NoteForm
		want string
	}{
		"unknown": {env("TERM", "xterm-256color"), NoteOSC9, "\x1b]9;icebath: done ]0;owned ; rm -rf ~ 31m — The reply is ready. ok\x07"},
		"iTerm2":  {env("TERM_PROGRAM", "iTerm.app"), NoteOSC9, "\x1b]9;icebath: done ]0;owned ; rm -rf ~ 31m — The reply is ready. ok\x07"},
		"foot":    {env("TERM", "foot"), NoteOSC777, "\x1b]777;notify;done ]0,owned , rm -rf ~ 31m;The reply is ready. ok\x07"},
		"vte":     {env("TERM", "xterm-256color", "VTE_VERSION", "7600"), NoteOSC777, "\x1b]777;notify;done ]0,owned , rm -rf ~ 31m;The reply is ready. ok\x07"},
		"kitty": {env("TERM", "xterm-kitty"), NoteOSC99, "\x1b]99;i=n1:d=0:e=1;" + base64.StdEncoding.EncodeToString([]byte("done ]0;owned ; rm -rf ~ 31m")) +
			"\x1b\\\x1b]99;i=n1:d=1:p=body:e=1;" + base64.StdEncoding.EncodeToString([]byte("The reply is ready. ok")) + "\x1b\\"},
		"apple":     {env("TERM_PROGRAM", "Apple_Terminal"), NoteNone, ""},
		"alacritty": {env("TERM", "alacritty"), NoteNone, ""},
	} {
		n := NotifierOf(c.env)
		if n.Form != c.form {
			t.Errorf("%s takes form %v, want %v", name, n.Form, c.form)
		}
		got := n.Sequence(hostile)
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		// Apart from the sequence's own escapes, no escape, BEL or C1 control from the title or line text remains
		inner := strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]"), "\x07")
		if n.Form != NoteOSC99 && strings.ContainsAny(inner, "\x1b\x07\x00\x9b\n") {
			t.Errorf("%s left a control character in %q", name, got)
		}
	}
	// Warp gets the alpha OSC 9 line and the agent payload in ASCII-only JSON, but a release that advertised the protocol before it rendered
	// payloads gets only the OSC 9 line
	warp := NotifierOf(env("TERM_PROGRAM", "WarpTerminal", "WARP_CLIENT_VERSION", "v0.2026.04.01.08.24.stable_01",
		"WARP_CLI_AGENT_PROTOCOL_VERSION", "3"))
	got := warp.Sequence(Note{Title: "Café", Body: "Ready ✓", Event: "stop", Session: "s1", Folder: "/home/ann/work"})
	want := "\x1b]9;icebath: Café — Ready ✓\x07" + `` + "\x1b]777;notify;warp://cli-agent;" +
		`{"v":1,"agent":"icebath","event":"stop","session_id":"s1","cwd":"/home/ann/work","project":"work","response":"Ready \u2713"}` + "\x07"
	if got != want {
		t.Errorf("warp:\n got %q\nwant %q", got, want)
	}
	if old := NotifierOf(env("TERM_PROGRAM", "WarpTerminal", "WARP_CLIENT_VERSION", "v0.2026.03.25.08.24.stable_05",
		"WARP_CLI_AGENT_PROTOCOL_VERSION", "1")); old.Warp != 0 || old.Form != NoteOSC9 {
		t.Errorf("a Warp release that does not render payloads gives %+v", old)
	}
	if asked := (Notifier{Form: NoteOSC777, Warp: 1}).Sequence(Note{Body: "Approve?", Event: "permission_request"}); strings.Contains(asked, "warp") {
		t.Errorf("the Warp payload went to an OSC 777 terminal: %q", asked)
	}
	// Through tmux, every sequence is wrapped and its escapes are doubled
	tmux := NotifierOf(env("TERM", "foot", "TMUX", "/tmp/tmux-1000/default,1,0"))
	if got := tmux.Sequence(Note{Title: "t", Body: "b"}); got != "\x1bPtmux;\x1b\x1b]777;notify;t;b\x07\x1b\\" {
		t.Errorf("through tmux: %q", got)
	}
	// A line past its bound is cut with an ellipsis
	if got := (Notifier{Form: NoteOSC9}).Sequence(Note{Body: strings.Repeat("a", 500)}); len([]rune(got)) != len("\x1b]9;icebath: ")+200+1 {
		t.Errorf("a long line is %d characters", len([]rune(got)))
	}
}
