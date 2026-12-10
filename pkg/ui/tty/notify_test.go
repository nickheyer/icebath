package tty

import (
	"encoding/base64"
	"strings"
	"testing"
)

// env builds a getenv lookup function from alternating key/value pairs.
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

// Verify desktop notification formatting, control-character sanitization, multiplexer wrapping, and Warp protocol gating.
func TestTheSequencesOfANotification(t *testing.T) {
	hostile := Note{Title: "done\x1b]0;owned\x07; rm -rf ~\x9b31m", Body: "The reply is ready.\nok\x00", Event: "stop", Session: "s1",
		Folder: "/home/ann/work", ID: "n1"}
	for name, c := range map[string]struct {
		env  func(string) string
		form NoteForm
		want string
	}{
		"unknown": {env("TERM", "xterm-256color"), NoteOSC9, "\x1b]9;icebath: done ]0;owned ; rm -rf ~ 31m - The reply is ready. ok\x07"},
		"iTerm2":  {env("TERM_PROGRAM", "iTerm.app"), NoteOSC9, "\x1b]9;icebath: done ]0;owned ; rm -rf ~ 31m - The reply is ready. ok\x07"},
		"foot":    {env("TERM", "foot"), NoteOSC777, "\x1b]777;notify;done ]0,owned , rm -rf ~ 31m;The reply is ready. ok\x07"},
		"vte":     {env("TERM", "xterm-256color", "VTE_VERSION", "7600"), NoteOSC777, "\x1b]777;notify;done ]0,owned , rm -rf ~ 31m;The reply is ready. ok\x07"},
		"kitty": {env("TERM", "xterm-kitty"), NoteOSC99, "\x1b]99;i=n1:d=0:e=1;" + base64.StdEncoding.EncodeToString([]byte("done ]0;owned ; rm -rf ~ 31m")) +
			"\x1b\\\x1b]99;i=n1:d=1:p=body:e=1;" + base64.StdEncoding.EncodeToString([]byte("The reply is ready. ok")) + "\x1b\\"},
		"apple":     {env("TERM_PROGRAM", "Apple_Terminal"), NoteNone, ""},
		"alacritty": {env("TERM", "alacritty"), NoteNone, ""},
	} {
		n := NotifierOf(c.env)
		if n.Form != c.form {
			t.Errorf("%s: Form = %v, want %v", name, n.Form, c.form)
		}
		got := n.Sequence(hostile)
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		// Verify no control bytes remain in the notification body.
		inner := strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]"), "\x07")
		if n.Form != NoteOSC99 && strings.ContainsAny(inner, "\x1b\x07\x00\x9b\n") {
			t.Errorf("%s left control characters in %q", name, got)
		}
	}
	// Warp emits both OSC 9 and the OSC 777 agent JSON payload, except on broken pre-render releases.
	warp := NotifierOf(env("TERM_PROGRAM", "WarpTerminal", "WARP_CLIENT_VERSION", "v0.2026.04.01.08.24.stable_01",
		"WARP_CLI_AGENT_PROTOCOL_VERSION", "3"))
	got := warp.Sequence(Note{Title: "Café", Body: "Ready ✓", Event: "stop", Session: "s1", Folder: "/home/ann/work"})
	want := "\x1b]9;icebath: Café - Ready ✓\x07\x1b]777;notify;warp://cli-agent;" +
		`{"v":1,"agent":"icebath","event":"stop","session_id":"s1","cwd":"/home/ann/work","project":"work","response":"Ready \u2713"}` + "\x07"
	if got != want {
		t.Errorf("warp:\n got %q\nwant %q", got, want)
	}
	if old := NotifierOf(env("TERM_PROGRAM", "WarpTerminal", "WARP_CLIENT_VERSION", "v0.2026.03.25.08.24.stable_05",
		"WARP_CLI_AGENT_PROTOCOL_VERSION", "1")); old.Warp != 0 || old.Form != NoteOSC9 {
		t.Errorf("unsupported Warp release returned %+v", old)
	}
	if asked := (Notifier{Form: NoteOSC777, Warp: 1}).Sequence(Note{Body: "Approve?", Event: "permission_request"}); strings.Contains(asked, "warp") {
		t.Errorf("unexpected Warp payload for OSC 777 terminal: %q", asked)
	}
	// Wrap sequences with doubled escapes for tmux.
	tmux := NotifierOf(env("TERM", "foot", "TMUX", "/tmp/tmux-1000/default,1,0"))
	if got := tmux.Sequence(Note{Title: "t", Body: "b"}); got != "\x1bPtmux;\x1b\x1b]777;notify;t;b\x07\x1b\\" {
		t.Errorf("tmux output = %q", got)
	}
	// Truncate lines exceeding the length cap with "...".
	if got := (Notifier{Form: NoteOSC9}).Sequence(Note{Body: strings.Repeat("a", 500)}); len([]rune(got)) != len("\x1b]9;icebath: ")+200+1 {
		t.Errorf("truncated length = %d runes", len([]rune(got)))
	}
}
