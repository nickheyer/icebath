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

// How a terminal shows a notification of the desktop a program asks for
type NoteForm int

const (
	// It shows none, so nothing is sent
	NoteNone NoteForm = iota
	// iTerm2's OSC 9, which alpha sends every terminal: one line of text
	NoteOSC9
	// rxvt's OSC 777 notify, which foot, WezTerm, Ghostty and the terminals of VTE take: a title and a body
	NoteOSC777
	// kitty's OSC 99: a title and a body, each in base64 so nothing in them reads as part of the sequence
	NoteOSC99
)

// The terminal a program runs in as its notifications go: the form it takes, what it is called, the version of Warp's agent protocol where
// Warp renders its payload, and whether tmux or screen stands between the program and it
type Notifier struct {
	Form NoteForm
	Name string
	Warp int
	// Wrapped for tmux, which passes a sequence on to the terminal under it when its allow-passthrough option is on
	Tmux bool
	// Wrapped for GNU screen
	Screen bool
}

// warpBroken maps each Warp channel to its last release that advertised the agent protocol but did not render payloads, taken from alpha
var warpBroken = map[string]string{"stable": "v0.2026.03.25.08.24.stable_05", "preview": "v0.2026.03.25.08.24.preview_05"}

// Version of Warp's agent protocol icebath speaks
const warpProtocol = 1

// The terminal the environment names, as Identify names it, and how it shows notifications. Any terminal it does not know takes OSC 9, as
// alpha sends it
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
		if _, known := titles[id.Name]; !known {
			n.Name = firstSaid(getenv("TERM_PROGRAM"), strings.ToLower(getenv("TERM")))
		}
	}
	return n
}

// The first of the names that says something
func firstSaid(names ...string) string {
	for _, name := range names {
		if name != "" {
			return name
		}
	}
	return "this terminal"
}

// Version of Warp's agent protocol to speak with a Warp that renders its payload, zero for one that does not: alpha's test of the
// variables Warp sets and of its releases that advertised the protocol before they rendered it
func warpVersion(getenv func(string) string) int {
	client, advertised := getenv("WARP_CLIENT_VERSION"), getenv("WARP_CLI_AGENT_PROTOCOL_VERSION")
	if client == "" || advertised == "" {
		return 0
	}
	for channel, last := range warpBroken {
		if strings.Contains(client, channel) && client <= last {
			return 0
		}
	}
	version, err := strconv.Atoi(strings.TrimSpace(advertised))
	if err != nil || version < 1 {
		version = 1
	}
	return min(version, warpProtocol)
}

// What a notification says: its title and one line under it, and for Warp the event it is of, stop as a reply ends and
// permission_request as the agent waits on the user, with the session and the folder it works in. The identity kitty keeps its parts
// together by
type Note struct {
	Title, Body     string
	Event, Session  string
	Folder, Project string
	ID              string
}

// Most characters a title and a line of a notification keep, as alpha bounds Warp's detail
const (
	noteTitle = 80
	noteBody  = 200
)

// Text of a notification on one line, every control character and escape a space, cut to the characters given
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

// Sequences that have the terminal show the notification, in its form, wrapped for tmux or screen. Nothing for a terminal that shows
// none. Warp gets alpha's OSC 9 and, where it renders it, its agent payload on OSC 777
func (n Notifier) Sequence(note Note) string {
	title, body := noteText(note.Title, noteTitle), noteText(note.Body, noteBody)
	var seqs []string
	switch n.Form {
	case NoteNone:
		return ""
	case NoteOSC9:
		line := "icebath: " + strings.Join(said(title, body), " — ")
		seqs = append(seqs, "\x1b]9;"+line+"\x07")
		if n.Warp > 0 {
			seqs = append(seqs, warpPayload(n.Warp, note, body))
		}
	case NoteOSC777:
		// The parts of OSC 777 are kept apart by semicolons, which the title and the line may not hold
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
			out.WriteString("\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\")
		case n.Screen:
			out.WriteString("\x1bP" + seq + "\x1b\\")
		default:
			out.WriteString(seq)
		}
	}
	return out.String()
}

// The parts that say something
func said(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// An identity kitty keeps the parts of a notification together by: letters, digits, dashes and underscores alone
func plainID(id string) string {
	return strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return r
		}
		return -1
	}, id)
}

// Warp's agent notification on OSC 777, alpha's payload: the version spoken, the agent, the event, the session, the folder and the project
// it works in, and the line as the response of a stop or the summary of a permission request, written as JSON of ASCII alone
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

// JSON with every character past ASCII written as its \u escape, as alpha's payload is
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

// Whether the terminal shows no notification a program asks for
func (n Notifier) Ignores() bool { return n.Form == NoteNone }

// Name of the form the terminal takes, as Status and the doctor say it
func (n Notifier) FormName() string {
	switch n.Form {
	case NoteOSC9:
		if n.Warp > 0 {
			return "OSC 9 and Warp's agent notifications"
		}
		return "OSC 9"
	case NoteOSC777:
		return "OSC 777"
	case NoteOSC99:
		return "OSC 99"
	}
	return "none"
}
