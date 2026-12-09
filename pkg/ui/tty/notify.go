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

// NoteForm is the escape sequence that a terminal takes for a desktop notification.
type NoteForm int

const (
	// NoteNone marks a terminal without desktop notifications, so icebath sends nothing
	NoteNone NoteForm = iota
	// NoteOSC9 is the iTerm2 OSC 9 form, which alpha sends to every terminal: one line of text
	NoteOSC9
	// NoteOSC777 is the rxvt OSC 777 notify form, which foot, WezTerm, Ghostty and VTE terminals take: a title and a body
	NoteOSC777
	// NoteOSC99 is the kitty OSC 99 form: a title and a body, both in base64 so that no character in them can break the sequence
	NoteOSC99
)

// Notifier describes how the terminal for a program takes desktop notifications. Form is the sequence form, Name is the terminal title,
// and Warp is the Warp agent protocol version, or 0 when Warp does not render the agent payload.
type Notifier struct {
	Form NoteForm
	Name string
	Warp int
	// Tmux reports whether to wrap each sequence for tmux. tmux passes a wrapped sequence through to the outer terminal only while its
	// allow-passthrough option is on.
	Tmux bool
	// Screen reports whether to wrap each sequence for GNU screen
	Screen bool
}

// warpBroken maps each Warp channel to its last release that advertised the agent protocol but did not render payloads. The release names
// come from alpha.
var warpBroken = map[string]string{"stable": "v0.2026.03.25.08.24.stable_05", "preview": "v0.2026.03.25.08.24.preview_05"}

// warpProtocol is the Warp agent protocol version that icebath speaks. warpVersion caps the advertised version at this value.
const warpProtocol = 1

// NotifierOf identifies the terminal from the environment with Identify and picks the notification form for that terminal. An
// unrecognized terminal gets OSC 9, the form that alpha sends, and takes its name from TERM_PROGRAM, then from TERM.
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

// firstSaid returns the first name that is not empty, or "this terminal" when every name is empty.
func firstSaid(names ...string) string {
	for _, name := range names {
		if name != "" {
			return name
		}
	}
	return "this terminal"
}

// warpVersion returns the Warp agent protocol version to speak with a Warp release that renders the agent payload, or 0 when the release
// does not render it. It follows the alpha check: Warp must set WARP_CLIENT_VERSION and WARP_CLI_AGENT_PROTOCOL_VERSION, and releases that
// advertised the protocol before they rendered it get 0. An advertised version that does not parse counts as 1, and the result never
// exceeds warpProtocol.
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

// Note is the content of a desktop notification: a title and one line of body text. For Warp it also carries the event, stop when a reply
// ends and permission_request when the agent waits on the user, plus the session, the working folder and the project. ID is the identifier
// that kitty uses to keep the notification parts together.
type Note struct {
	Title, Body     string
	Event, Session  string
	Folder, Project string
	ID              string
}

// noteTitle and noteBody cap the characters in a notification title and body line. alpha uses the same bounds for the Warp detail.
const (
	noteTitle = 80
	noteBody  = 200
)

// noteText puts text on one line for a notification. It turns every control character, line or paragraph separator and invalid byte into
// a space, collapses runs of white space, and cuts text longer than most runes to most-3 runes plus three periods.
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

// Sequence returns the escape sequences that make the terminal show note in its form, wrapped for tmux or GNU screen. It returns an empty
// string for a terminal without notifications. Warp gets the alpha OSC 9 line and, when Warp renders the agent payload, that payload on
// OSC 777.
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
		// OSC 777 separates its parts with semicolons, so each semicolon in the title or the line becomes a comma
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

// said returns the parts that are not empty, in order.
func said(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// plainID keeps only the ASCII letters, digits, dashes and underscores in id, the characters that kitty allows in a notification
// identifier.
func plainID(id string) string {
	return strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return r
		}
		return -1
	}, id)
}

// warpPayload builds the Warp agent notification on OSC 777 with the alpha payload: the protocol version, the agent, the event, the
// session, the working folder, the project, which defaults to the folder name, and the line under the response key for a stop or under
// the summary key for a permission request. The payload is ASCII-only JSON.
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

// ascii rewrites every non-ASCII character in the JSON text as a \u escape, with a surrogate pair above U+FFFF, like the alpha payload.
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

// Ignores reports whether the terminal has no desktop notification support.
func (n Notifier) Ignores() bool { return n.Form == NoteNone }

// FormName returns the notification form name that the status and doctor reports show.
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
