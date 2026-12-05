package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Another coding agent of this computer whose conversations icebath imports, such as Claude Code: what an importer plugin registers
type Importer struct {
	// Name an imported session keeps as its source and the command line takes
	Name  string
	Title string
	// Folder the agent keeps its sessions in, as the variables of the profile that imports name it
	Root func(getenv func(name string) string) string
	// Session files under the root, in any order
	Files func(root string) []string
	// Whether the path is a session file of the agent, from the path alone and the root
	Owns func(path, root string) bool
	// The conversation of one of its files
	Parse func(path string) (*Imported, error)
}

// Registrant that imports the conversations of other agents. A registrant that keeps no store says so with no stores
type Importing interface {
	Importers() []Importer
}

// Conversation of another agent read from its file
type Imported struct {
	// Name of the importer that read it
	Importer string
	Path     string
	// Id the agent gave it, empty when its file names none
	ID        string
	Directory string
	Title     string
	Modified  time.Time
	Messages  []*sessionsv1.Message
}

// Messages between the user and the agent
func (f *Imported) Turns() int {
	n := 0
	for _, m := range f.Messages {
		if m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && m.GetText() != "" {
			n++
		}
	}
	return n
}

// Every importer the registrants offer, those of nested registries in their place, the first of a name winning
func (r *Registry) Importers() []Importer {
	var out []Importer
	for _, registrant := range r.registrants {
		importing, ok := registrant.(Importing)
		if !ok {
			continue
		}
		for _, importer := range importing.Importers() {
			if !slices.ContainsFunc(out, func(i Importer) bool { return i.Name == importer.Name }) {
				out = append(out, importer)
			}
		}
	}
	return out
}

// Importer of the name, false when none has it
func (r *Registry) Importer(name string) (Importer, bool) {
	for _, importer := range r.Importers() {
		if importer.Name == name {
			return importer, true
		}
	}
	return Importer{}, false
}

// Where an agent the server imports from keeps its sessions, as a sentence the app or the command line says ends with it: in its folder,
// otherwise on the server's computer
func Kept(importer *sessionsv1.Importer) string {
	if folder := importer.GetFolder(); folder != "" {
		return "in " + fsx.Tilde(folder)
	}
	return "on the server's computer"
}

// Importers that claim a session file from its path alone and their roots as the variables of the profile name them: the one that does,
// several when the path could be of more than one, none for a path that says nothing
func (r *Registry) Claim(path string, getenv func(name string) string) []Importer {
	var out []Importer
	for _, importer := range r.Importers() {
		if importer.Owns(path, importer.Root(getenv)) {
			out = append(out, importer)
		}
	}
	return out
}

// Discover returns the agent's conversations under its root, newest file first, each with a message: every conversation, or the newest
// limit conversations when limit is above zero, reading the newest files one at a time until it has them.
func (i Importer) Discover(root string, limit int) []*Imported {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	type file struct {
		path     string
		modified time.Time
	}
	var files []file
	for _, path := range i.Files(resolved) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || real == resolved || !fsx.Within(real, resolved) {
			continue
		}
		if info, err := os.Stat(real); err == nil && info.Mode().IsRegular() {
			files = append(files, file{path: real, modified: info.ModTime()})
		}
	}
	slices.SortFunc(files, func(a, b file) int { return b.modified.Compare(a.modified) })
	var out []*Imported
	for _, f := range files {
		if limit > 0 && len(out) >= limit {
			break
		}
		if session, err := i.Parse(f.path); err == nil && session.Turns() > 0 {
			out = append(out, session)
		}
	}
	return out
}

// Objects of the lines of a JSONL file, lines that are not objects skipped, and when the file last changed
func Lines(path string) ([]map[string]any, time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	text := strings.ReplaceAll(strings.ToValidUTF8(string(data), "�"), "\r\n", "\n")
	var out []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var object map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(scanner.Text())), &object) == nil && object != nil {
			out = append(out, object)
		}
	}
	return out, info.ModTime(), scanner.Err()
}

// User messages an agent writes itself, which are not part of the conversation
var scaffolding = regexp.MustCompile(`(?i)^<(user_instructions|environment_context|recommended_plugins|skills_instructions|` +
	`permissions[_-]instructions|turn_context|command-name|command-message|local-command-stdout|system-reminder)\b`)

// Message of text the user or the model wrote, none for what an agent wrote itself into the user's turn
func Said(role, text, reasoning string) []*sessionsv1.Message {
	if role == "user" {
		if scaffolding.MatchString(strings.TrimLeft(text, " \t\r\n")) || strings.TrimSpace(text) == "" {
			return nil
		}
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: text}}
	}
	return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: reasoning}}
}

// Time of a message as an agent wrote it, nil for none it can read
func Stamp(at string) *timestamppb.Timestamp {
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return timestamppb.New(t)
	}
	return nil
}

// Conversation as icebath keeps it: a reply's reasoning, text and tool calls in one message, the calls an agent writes one line each among
// them, text of the same role in a row joined, tool results naming their tools, and a conversation that opens with a reply given a user
// message before it. The title is the start of the first user message when the agent kept none
func (f *Imported) Settle() {
	var out []*sessionsv1.Message
	names := map[string]string{}
	joined := func(a, b string) string {
		return strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{a, b}, func(s string) bool { return s == "" }), "\n\n"))
	}
	for _, m := range f.Messages {
		for _, call := range m.GetToolCalls() {
			names[call.GetId()] = call.GetName()
		}
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			m.ToolName = names[m.GetToolCallId()]
		}
		// Calls made at once that the agent wrote one line each, before any of their results
		if n := len(out); n > 0 && m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && m.GetText() == "" && m.GetReasoning() == "" &&
			len(m.GetToolCalls()) > 0 && out[n-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(out[n-1].GetToolCalls()) > 0 {
			out[n-1].ToolCalls = append(out[n-1].ToolCalls, m.GetToolCalls()...)
			continue
		}
		if n := len(out); n > 0 && m.GetRole() != sessionsv1.Role_ROLE_TOOL && out[n-1].GetRole() == m.GetRole() && len(out[n-1].GetToolCalls()) == 0 {
			last := out[n-1]
			last.Text, last.Reasoning, last.ToolCalls = joined(last.GetText(), m.GetText()), joined(last.GetReasoning(), m.GetReasoning()), m.GetToolCalls()
			continue
		}
		out = append(out, m)
	}
	if len(out) > 0 && out[0].GetRole() != sessionsv1.Role_ROLE_USER {
		out = append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "(imported session begins with an assistant reply)"}}, out...)
	}
	f.Messages = out
	if f.Title == "" {
		f.Title = f.opening()
	}
}

// First line of the first user message, empty for none
func (f *Imported) opening() string {
	for _, m := range f.Messages {
		if m.GetRole() == sessionsv1.Role_ROLE_USER {
			line, _, _ := strings.Cut(strings.TrimSpace(m.GetText()), "\n")
			return line
		}
	}
	return ""
}

// Where an imported session came from, as its origin keeps it
type origin struct {
	From struct {
		Tool    string `json:"tool"`
		Path    string `json:"path"`
		Foreign string `json:"foreign_session_id"`
	} `json:"imported_from"`
}

// Stored sessions by where each was imported from, the agent with the id of its session there and the agent with the file, the first of
// each in the order they were given, so each conversation of an import is looked up rather than every stored session read for it
type Held struct {
	foreign, files map[[2]string]string
}

// Stored sessions by where each was imported from, each origin read once
func Holdings(stored []*sessionsv1.Session) *Held {
	h := &Held{foreign: map[[2]string]string{}, files: map[[2]string]string{}}
	for _, s := range stored {
		var held origin
		if json.Unmarshal([]byte(s.GetPeer().GetOrigin()), &held) != nil {
			continue
		}
		foreign, file := [2]string{held.From.Tool, held.From.Foreign}, [2]string{held.From.Tool, held.From.Path}
		if _, ok := h.foreign[foreign]; !ok {
			h.foreign[foreign] = s.GetId()
		}
		if _, ok := h.files[file]; !ok {
			h.files[file] = s.GetId()
		}
	}
	return h
}

// Id of the stored session the conversation was imported as before, from the same session of the agent or, when it has no id, the same file
func (h *Held) Of(f *Imported) (string, bool) {
	at, kept := [2]string{f.Importer, f.Path}, h.files
	if f.ID != "" {
		at, kept = [2]string{f.Importer, f.ID}, h.foreign
	}
	id, ok := kept[at]
	return id, ok
}

// Whether a session of the importer was imported from the file, which a count of what an import would bring reads without parsing the file
func (h *Held) File(importer, path string) bool {
	_, ok := h.files[[2]string{importer, path}]
	return ok
}

// The conversation of the session a transcript imports, read back from where it came from, false for a transcript of no other agent
func ImportedOf(t *sessionsv1.Transcript) (*Imported, bool) {
	var held origin
	if json.Unmarshal([]byte(t.GetSession().GetPeer().GetOrigin()), &held) != nil || held.From.Tool == "" {
		return nil, false
	}
	return &Imported{Importer: held.From.Tool, Path: held.From.Path, ID: held.From.Foreign}, true
}

// Transcripts with each session placed after the one it continues when that one is among them, so every one finds its parent stored. A loop
// of parents keeps the order it came in
func ParentsFirst(transcripts []*sessionsv1.Transcript) []*sessionsv1.Transcript {
	held := map[string]*sessionsv1.Transcript{}
	for _, t := range transcripts {
		if id := t.GetSession().GetId(); id != "" && held[id] == nil {
			held[id] = t
		}
	}
	placed := map[*sessionsv1.Transcript]bool{}
	out := make([]*sessionsv1.Transcript, 0, len(transcripts))
	var place func(t *sessionsv1.Transcript, seen map[*sessionsv1.Transcript]bool)
	place = func(t *sessionsv1.Transcript, seen map[*sessionsv1.Transcript]bool) {
		if placed[t] || seen[t] {
			return
		}
		seen[t] = true
		if parent, ok := held[t.GetSession().GetParentId()]; ok {
			place(parent, seen)
		}
		placed[t] = true
		out = append(out, t)
	}
	for _, t := range transcripts {
		place(t, map[*sessionsv1.Transcript]bool{})
	}
	return out
}

// The conversation as a new session of the profile, the one in use for none, with where it came from. The store gives it its id
func (f *Imported) Transcript(title, profile string) *sessionsv1.Transcript {
	var held origin
	held.From.Tool, held.From.Path, held.From.Foreign = f.Importer, f.Path, f.ID
	from, _ := json.Marshal(held)
	// The session's title gives the agent and the conversation in full: its opening line or first sentence, otherwise its file's name, and
	// only the agent when neither fits a title
	named := "Imported from " + title
	for _, first := range []string{DeriveTitle(f.opening(), ""), strings.TrimSuffix(filepath.Base(f.Path), filepath.Ext(f.Path))} {
		if whole := named + ": " + first; first != "" && utf8.RuneCountInString(whole) <= MaxTitle {
			named = whole
			break
		}
	}
	directory := ""
	if fsx.IsDir(f.Directory) {
		directory = f.Directory
	}
	created := timestamppb.New(f.Modified)
	for _, m := range f.Messages {
		if m.GetTime() != nil {
			created = m.GetTime()
			break
		}
	}
	return &sessionsv1.Transcript{
		Session:  &sessionsv1.Session{Profile: profile, Source: f.Importer, Directory: directory, Created: created, Title: named, TitleSource: TitleUser, Peer: &sessionsv1.Peer{Origin: string(from)}, EndReason: EndImported},
		Messages: f.Messages,
	}
}
