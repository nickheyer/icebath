package tty

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NoteForm identifies the escape sequence format used for desktop notifications.
type NoteForm int

const (
	// NoteNone disables desktop notifications.
	NoteNone NoteForm = iota
	// NoteOSC9 uses single-line iTerm2 OSC 9 notifications.
	NoteOSC9
	// NoteOSC777 uses rxvt OSC 777 notifications with title and body.
	NoteOSC777
	// NoteOSC99 uses kitty OSC 99 notifications with base64-encoded title and body.
	NoteOSC99
)

// Notifier configures desktop notification formatting and multiplexer wrapping for a terminal.
type Notifier struct {
	Form NoteForm
	Name string
	Warp int
	// Tmux reports whether to wrap sequences for tmux passthrough.
	Tmux bool
	// Screen reports whether to wrap sequences for GNU screen.
	Screen bool
}

// warpBroken lists the last Warp client versions per channel that advertised agent protocol support without rendering it.
var warpBroken = [...]struct{ channel, last string }{{"stable", "v0.2026.03.25.08.24.stable_05"}, {"preview", "v0.2026.03.25.08.24.preview_05"}}

// warpProtocol is the supported Warp agent notification protocol version.
const warpProtocol = 1

// NotifierOf detects the terminal from getenv and selects its desktop notification format.
func NotifierOf(getenv func(string) string) Notifier {
	id := Identify(getenv)
	n := Notifier{Tmux: id.Tmux, Screen: id.Screen, Name: id.Title()}
	switch id.Name {
	case "warp":
		n.Form, n.Warp = NoteOSC9, warpVersion(getenv)
	case "kitty":
		n.Form = NoteOSC99
	case "iterm":
		n.Form = NoteOSC9
	case "ghostty", "wezterm", "foot", "urxvt", "vte":
		n.Form = NoteOSC777
	case "apple", "alacritty", "vscode", "linux", "dumb":
		n.Form = NoteNone
	default:
		n.Form = NoteOSC9
		if _, known := titles()[id.Name]; !known {
			n.Name = firstSaid(getenv("TERM_PROGRAM"), strings.ToLower(getenv("TERM")))
		}
	}
	return n
}

// firstSaid returns the first non-empty string, or "this terminal".
func firstSaid(names ...string) string {
	for _, name := range names {
		if name != "" {
			return name
		}
	}
	return "this terminal"
}

// warpVersion returns the Warp agent notification protocol version supported by the running Warp release, or 0 if unsupported.
func warpVersion(getenv func(string) string) int {
	client, advertised := getenv("WARP_CLIENT_VERSION"), getenv("WARP_CLI_AGENT_PROTOCOL_VERSION")
	if client == "" || advertised == "" {
		return 0
	}
	for _, broken := range warpBroken {
		if strings.Contains(client, broken.channel) && client <= broken.last {
			return 0
		}
	}
	version, err := strconv.Atoi(strings.TrimSpace(advertised))
	if err != nil || version < 1 {
		version = 1
	}
	return min(version, warpProtocol)
}

// Note stores desktop notification content, optional Warp metadata, and a kitty notification ID.
type Note struct {
	Title, Body     string
	Event, Session  string
	Folder, Project string
	ID              string
}

// noteTitle and noteBody cap notification title and body rune lengths.
const (
	noteTitle = 80
	noteBody  = 200
)

// noteText sanitizes text to a single collapsed line truncated to at most most runes.
func noteText(text string, most int) string {
	text = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) || r == utf8.RuneError {
			return ' '
		}
		return r
	}, text)), " ")
	if utf8.RuneCountInString(text) > most {
		runes := []rune(text)
		text = string(runes[:max(most-3, 0)]) + "..."
	}
	return text
}

// Sequence formats note as terminal escape sequences wrapped for tmux or screen, or returns "" for NoteNone.
func (n Notifier) Sequence(note Note) string {
	title, body := noteText(note.Title, noteTitle), noteText(note.Body, noteBody)
	var seqs []string
	switch n.Form {
	case NoteNone:
		return ""
	case NoteOSC9:
		line := "icebath: " + strings.Join(said(title, body), " - ")
		seqs = append(seqs, "\x1b]9;"+line+"\x07")
		if n.Warp > 0 {
			seqs = append(seqs, warpPayload(n.Warp, note, body))
		}
	case NoteOSC777:
		// Replace semicolons because OSC 777 uses them as field delimiters.
		field := strings.NewReplacer(";", ",")
		seqs = append(seqs, "\x1b]777;notify;"+field.Replace(firstSaid(title, "icebath"))+";"+field.Replace(body)+"\x07")
	case NoteOSC99:
		id := firstSaid(plainID(note.ID), "icebath")
		encode := base64.StdEncoding.EncodeToString
		seqs = append(seqs, "\x1b]99;i="+id+":d=0:e=1;"+encode([]byte(firstSaid(title, "icebath")))+"\x1b\\",
			"\x1b]99;i="+id+":d=1:p=body:e=1;"+encode([]byte(body))+"\x1b\\")
	}
	var out strings.Builder
	for _, seq := range seqs {
		switch {
		case n.Tmux:
			out.WriteString("\x1bPtmux;")
			out.WriteString(strings.ReplaceAll(seq, "\x1b", "\x1b\x1b"))
			out.WriteString("\x1b\\")
		case n.Screen:
			out.WriteString("\x1bP")
			out.WriteString(seq)
			out.WriteString("\x1b\\")
		default:
			out.WriteString(seq)
		}
	}
	return out.String()
}

// said returns all non-empty strings from parts in order.
func said(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// plainID filters id to ASCII characters allowed in kitty notification IDs.
func plainID(id string) string {
	return strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return r
		}
		return -1
	}, id)
}

// warpPayload builds the ASCII-encoded JSON payload for Warp's OSC 777 agent notification.
func warpPayload(version int, note Note, line string) string {
	key := "response"
	if note.Event == "permission_request" {
		key = "summary"
	}
	project := note.Project
	if project == "" && note.Folder != "" {
		project = filepath.Base(note.Folder)
	}
	fields := [][2]any{{"v", version}, {"agent", "icebath"}, {"event", firstSaid(note.Event, "stop")}, {"session_id", note.Session},
		{"cwd", note.Folder}, {"project", project}, {key, line}}
	var body strings.Builder
	body.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			body.WriteByte(',')
		}
		name, _ := json.Marshal(field[0])
		value, _ := json.Marshal(field[1])
		body.Write(name)
		body.WriteByte(':')
		body.WriteString(ascii(string(value)))
	}
	body.WriteByte('}')
	return "\x1b]777;notify;warp://cli-agent;" + body.String() + "\x07"
}

// ascii escapes non-ASCII runes in JSON text as \uXXXX (with surrogate pairs above U+FFFF).
func ascii(text string) string {
	var out strings.Builder
	for _, r := range text {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.String()
}

// Ignores reports whether desktop notifications are disabled.
func (n Notifier) Ignores() bool { return n.Form == NoteNone }

// FormName returns a human-readable description of the notification format.
func (n Notifier) FormName() string {
	switch n.Form {
	case NoteOSC9:
		if n.Warp > 0 {
			return "OSC 9 and Warp agent notifications"
		}
		return "OSC 9"
	case NoteOSC777:
		return "OSC 777"
	case NoteOSC99:
		return "OSC 99"
	}
	return "none"
}
