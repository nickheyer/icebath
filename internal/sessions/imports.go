package sessions

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

// Importer describes an external coding agent supporting session import.
type Importer struct {
	// Name is the CLI/source identifier and Title is the display name.
	Name  string
	Title string
	// Root returns the external agent's session directory using getenv.
	Root func(getenv func(name string) string) string
	// Files returns session file paths under root.
	Files func(root string) []string
	// Owns reports whether path belongs to this importer given root.
	Owns func(path, root string) bool
	// Parse parses a single session file into an Imported conversation.
	Parse func(path string) (*Imported, error)
}

// Importing is implemented by registrants that provide session Importers.
type Importing interface {
	Importers() []Importer
}

// Imported contains a conversation parsed from an external agent file.
type Imported struct {
	// Importer is the name of the importer that parsed this file.
	Importer string
	Path     string
	// ID is the external agent's session ID, if present.
	ID        string
	Directory string
	Title     string
	Modified  time.Time
	Messages  []*sessionsv1.Message
}

// Turns counts user messages and non-empty assistant messages.
func (f *Imported) Turns() int {
	n := 0
	for _, m := range f.Messages {
		if m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && m.GetText() != "" {
			n++
		}
	}
	return n
}

// Importers returns all registered Importer definitions, keeping the first per name.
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

// Importer looks up a registered Importer by name.
func (r *Registry) Importer(name string) (Importer, bool) {
	for _, importer := range r.Importers() {
		if importer.Name == name {
			return importer, true
		}
	}
	return Importer{}, false
}

// Kept formats where an importer stores its sessions for display.
func Kept(importer *sessionsv1.Importer) string {
	if folder := importer.GetFolder(); folder != "" {
		return "in " + fsx.Tilde(folder)
	}
	return "on the server's computer"
}

// Claim returns all importers with an Owns predicate matching path.
func (r *Registry) Claim(path string, getenv func(name string) string) []Importer {
	var out []Importer
	for _, importer := range r.Importers() {
		if importer.Owns(path, importer.Root(getenv)) {
			out = append(out, importer)
		}
	}
	return out
}

// ForeignLimit is the largest session file of another agent that icebath previews or imports.
const ForeignLimit = 32 << 20

// ErrForeignLarge refuses a session file of another agent over ForeignLimit before it is read.
var ErrForeignLarge = errors.New("This session file is larger than the 32 MB preview and import limit.")

// Read parses the session file at path, refusing one over ForeignLimit before reading it, so a huge log never turns a preview into an
// unbounded read.
func (i Importer) Read(path string) (*Imported, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > ForeignLimit {
		return nil, ErrForeignLarge
	}
	return i.Parse(path)
}

// Listed lists the session files under root, newest first, without reading them.
func (i Importer) Listed(root string) []string {
	return i.newest(root)
}

// Handle returns the opaque identifier of the session file at path read by the named importer. Clients name a listed file by its handle,
// so a request never has to carry a server path.
func Handle(importer, path string) string {
	sum := sha256.Sum256([]byte(importer + ":" + path))
	return hex.EncodeToString(sum[:])
}

// Handled finds the importer and file a handle names among the files every importer lists under its folder.
func (r *Registry) Handled(handle string, getenv func(name string) string) (Importer, string, bool) {
	for _, importer := range r.Importers() {
		for _, path := range importer.Listed(importer.Root(getenv)) {
			if Handle(importer.Name, path) == handle {
				return importer, path, true
			}
		}
	}
	return Importer{}, "", false
}

// Listing reports whether path is one of the session files the importer lists under its folder, comparing both after following links
// so a folder reached through a link still matches.
func (i Importer) Listing(path, root string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(i.newest(root), func(listed string) bool {
		resolved, err := filepath.EvalSymlinks(listed)
		return err == nil && resolved == real
	})
}

// Discover finds and parses external conversations under root, newest first, up to limit (all if limit <= 0).
func (i Importer) Discover(root string, limit int) []*Imported {
	var out []*Imported
	for _, path := range i.newest(root) {
		if limit > 0 && len(out) >= limit {
			break
		}
		if session, err := i.Read(path); err == nil && session.Turns() > 0 {
			out = append(out, session)
		}
	}
	return out
}

// Page parses one page of the session files under root, newest first. The files are paged before they are read, so a request for a
// page never scans every transcript in the folder. It returns the conversations of the page, the offset of the next page (0 when
// none follows), and how many files of the page could not be read or hold no messages.
func (i Importer) Page(root string, offset, limit int) (out []*Imported, next, unreadable int) {
	files := i.newest(root)
	offset = min(max(offset, 0), len(files))
	end := min(offset+max(limit, 0), len(files))
	for _, path := range files[offset:end] {
		session, err := i.Read(path)
		if err != nil || session.Turns() == 0 {
			unreadable++
			continue
		}
		out = append(out, session)
	}
	if end < len(files) {
		next = end
	}
	return out, next, unreadable
}

// newest lists the regular session files under root, most recently modified first, leaving out links that lead outside root.
func (i Importer) newest(root string) []string {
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
	paths := make([]string, len(files))
	for at, f := range files {
		paths[at] = f.path
	}
	return paths
}

// Excerpt returns the start of the first user or assistant message, at most limit characters.
func (f *Imported) Excerpt(limit int) string {
	for _, m := range f.Messages {
		if text := strings.TrimSpace(m.GetText()); text != "" &&
			(m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT) {
			if utf8.RuneCountInString(text) <= limit {
				return text
			}
			return string([]rune(text)[:limit])
		}
	}
	return ""
}

// Lines reads JSON object lines from a JSONL file (skipping non-objects) and returns the file's modification time.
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
	text := strings.ReplaceAll(strings.ToValidUTF8(string(data), "\ufffd"), "\r\n", "\n")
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

// scaffolding matches synthetic XML wrapper tags injected by external agents into user turns.
var scaffolding = regexp.MustCompile(`(?i)^<(user_instructions|environment_context|recommended_plugins|skills_instructions|` +
	`permissions[_-]instructions|turn_context|command-name|command-message|local-command-stdout|system-reminder)\b`)

// Said constructs a user or assistant message, filtering out blank or scaffolding-only user text.
func Said(role, text, reasoning string) []*sessionsv1.Message {
	if role == "user" {
		if scaffolding.MatchString(strings.TrimLeft(text, " \t\r\n")) || strings.TrimSpace(text) == "" {
			return nil
		}
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: text}}
	}
	return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: reasoning}}
}

// Stamp parses an RFC3339Nano timestamp into a protobuf Timestamp, returning nil on error.
func Stamp(at string) *timestamppb.Timestamp {
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return timestamppb.New(t)
	}
	return nil
}

// Settle normalizes imported messages: merging consecutive tool calls, joining adjacent same-role text, attaching tool names to results, ensuring a leading user turn, and filling missing titles.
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
		// Merge consecutive tool-call-only assistant messages emitted across multiple lines.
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

// requestHeading matches the heading another agent writes between an attachment listing and the request itself.
var requestHeading = regexp.MustCompile(`(?im)^#{1,6}\s*My request:\s*$`)

// opening returns the first line of the first user message, or "". When the message lists attachments before a "My request:" heading,
// the line comes from the request after it, so the title names what was asked rather than the files.
func (f *Imported) opening() string {
	for _, m := range f.Messages {
		if m.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		text := strings.TrimSpace(m.GetText())
		if at := requestHeading.FindStringIndex(text); at != nil {
			if request := strings.TrimSpace(text[at[1]:]); request != "" {
				text = request
			}
		}
		line, _, _ := strings.Cut(text, "\n")
		return strings.TrimLeft(strings.TrimSpace(line), "# ")
	}
	return ""
}

// origin decodes the imported_from JSON metadata stored in Session.Peer.Origin.
type origin struct {
	From struct {
		Tool    string `json:"tool"`
		Path    string `json:"path"`
		Foreign string `json:"foreign_session_id"`
	} `json:"imported_from"`
}

// Held indexes previously imported sessions by external session ID and source file path.
type Held struct {
	foreign, files map[[2]string]string
}

// Holdings builds a Held lookup index from existing stored sessions.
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

// Held.Of returns the stored session ID for an already-imported conversation, matching by external ID or file path.
func (h *Held) Of(f *Imported) (string, bool) {
	at, kept := [2]string{f.Importer, f.Path}, h.files
	if f.ID != "" {
		at, kept = [2]string{f.Importer, f.ID}, h.foreign
	}
	id, ok := kept[at]
	return id, ok
}

// File reports whether a session from importer and path has already been imported.
func (h *Held) File(importer, path string) bool {
	_, ok := h.files[[2]string{importer, path}]
	return ok
}

// ImportedOf reconstructs an Imported source reference from a transcript's origin metadata.
func ImportedOf(t *sessionsv1.Transcript) (*Imported, bool) {
	var held origin
	if json.Unmarshal([]byte(t.GetSession().GetPeer().GetOrigin()), &held) != nil || held.From.Tool == "" {
		return nil, false
	}
	return &Imported{Importer: held.From.Tool, Path: held.From.Path, ID: held.From.Foreign}, true
}

// ParentsFirst topologically sorts transcripts so parent sessions precede their continuations, breaking cycles in input order.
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

// Transcript converts f into a new sessionsv1.Transcript for profile with origin metadata and a bounded title.
func (f *Imported) Transcript(title, profile string) *sessionsv1.Transcript {
	var held origin
	held.From.Tool, held.From.Path, held.From.Foreign = f.Importer, f.Path, f.ID
	from, _ := json.Marshal(held)
	// Build the title from the importer name plus the first line or filename stem if it fits MaxTitle.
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
