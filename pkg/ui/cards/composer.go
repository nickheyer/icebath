package cards

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/filedrop"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Rows the input grows to before it scrolls
const maxInputRows = 6

// Rows the input keeps while it holds less
const minInputRows = 2

// Rows the completion popup shows at most
const popupRows = 8

// One file attached to the next message
type attachment struct {
	Path  string
	Media string
	Data  []byte
}

// Candidates the app offers for one prompt text, the highlighted one and the offset they replace from
type completion struct {
	value   string
	items   []string
	descs   []string
	texts   []string
	groups  []string
	idx     int
	replace int
	// Whether the highlight was moved, the only case besides a command name in which enter takes the suggestion instead of sending
	moved bool
	// Whether every row only informs, such as a row saying completion is unavailable, the keys passing through to the prompt
	info bool
}

// Candidate an app completion source offers, its text put in from the replace offset. One without text only informs
type Offer struct {
	Text    string
	Display string
	Meta    string
	// Heading the candidate is listed under, the candidates of one heading coming together. Headings show once the list holds more than
	// one
	Group string
}

// Pasted text a label in the prompt stands for, or a file attached to the prompt beside its text, kept with the prompt in the history and
// the drafts: Text for a paste, Path and Mime for an attached file
type Chip struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Text  string `json:"text,omitempty"`
	Path  string `json:"path,omitempty"`
	Mime  string `json:"mime,omitempty"`
}

// Prompt as it was sent or left as a draft, with the chips of its labels, the session it was typed in, the folder and when
type Entry struct {
	Text    string `json:"text"`
	Chips   []Chip `json:"chips,omitempty"`
	Session string `json:"sid,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	At      int64  `json:"ts,omitempty"`
}

// Prompts every composer recalls, one store shared by all of them and read at each recall
type History interface {
	// Entries oldest first
	Entries() []Entry
	// Records a sent prompt, an older entry with the same text giving way to it
	Add(Entry)
}

// Clickable send button on the first input row, in composer coordinates
type sendButton struct {
	x, y, w int
}

// Most edits the undo trail keeps
const undoLimit = 200

// Most bytes of prompt text the undo trail keeps over all its edits, so a long prompt edited many times holds a few copies of itself at most
const undoBytes = 4 << 20

// Prompt an undo or redo returns to, its text and the cursor as a rune offset
type composerSnap struct {
	value  string
	cursor int
}

// Multi line prompt with a history ring over the shared store, the app's completion candidates, attachments and a draft kept per session
type Composer struct {
	ta      textarea.Model
	focused bool
	// Entries of the store as they read when recall left the draft, the ring the cursor walks until the next send or the return to the draft
	ring   []Entry
	cursor int
	draft  string
	// What was typed into recalled entries, kept while moving through the ring and dropped at the next send
	edits map[int]string
	// Files attached to the draft, set aside while a recalled entry with its own is in view
	draftFiles []attachment
	// Files read for the prompt of a session after the prompt took another session's draft, by session, attached when it comes back
	away map[string][]attachment
	// Reverse search through the history while it runs
	search      *historySearch
	comp        *completion
	quiet       string
	attachments []attachment
	dir         string
	draftPath   string
	drafts      drafts
	// Text and paths of the attached files of the draft as last written to its file
	last      string
	lastFiles []string
	baseDir   func() string
	theme     theme.Theme
	keys      *keys.Map
	busy      bool
	button    sendButton
	cut       int
	// Rows the input took in the last view
	shown      int
	width      int
	undo, redo []composerSnap
	// Number that changes whenever the draft is replaced as a whole rather than edited in place
	revision int
	// Rows the prompt keeps while it holds less
	minRows   int
	SessionID string
	// Store of the prompts the history ring recalls, nil keeping nothing
	History History
	// Reports whether nothing typed may reach disk, the draft and history kept in memory alone
	Volatile func() bool
	// Hands every sent line to the app as typed, commands included
	Literal bool
	// Takes a paste of the paths of files dropped on the terminal as attachments: an image as an image of the message (drop.go), another
	// file or a folder as Mention writes it, the path as it was where Mention is nil or writes nothing
	Drops   bool
	Mention func(path string, folder bool) string
	// Folder the images pasted from the clipboard or as data, and the pages rendered from PDFs, are kept in for the labels that name them
	// (clipboard.go). The system's temporary folder when empty
	Pasted string
	// The program the clipboard image needs, or why no desktop clipboard is reachable, was said in full once, so it is said in short since
	warned bool
	// Takes a PDF dropped on the terminal, as /image takes one with the pages named: the app puts its pages in at the cursor, as images or
	// as text for a model that takes no images. nil leaves a PDF a file Mention writes (pdf.go)
	Pages func(path, pages string) tea.Cmd
	// Text an empty prompt shows in place of the command and palette legend
	Hint string
	// Puts the highlighted offer in from its replace offset when the popup is accepted
	Apply func(text string, replace int) tea.Cmd
	// Called before the prompt is read for sending, for an app that rewrites its draft first
	Sending func()
	// Stops the running reply, what the send button does while a reply runs and nothing is typed
	OnStop func() tea.Cmd
	// Whether the session is out of reach, the send button showing it cannot send
	Offline bool
	// Steps the send button has pulsed through while a reply runs, moved on by Animate
	Phase int
	// Seconds the send button has pulsed for since the reply began
	pulse float64
	// Revision of the theme the input is painted in, the rows of the input as last drawn, and the completion popup as last drawn
	themed uint64
	drawn  inputShot
	popped popupShot
	// What the input was last fitted for, and the send button as last painted
	fitted inputFit
	pill   buttonShot
	// Names of the images being read off the UI loop to attach, said in the status until they are read
	reading []string
	// Prompts put aside (stash.go), the file the stash of the bound session is kept in, empty keeping it in memory, and the count of the
	// readings of such a file, so one a later binding overtook is dropped
	stash     Stash
	stashPath string
	stashRead int
	// Setting values the kit holds by name, which the prompt reads its stash's return after a send and the folding of long pastes from; nil
	// keeps the defaults
	Settings func() map[string]string
	// Pastes folded into chips (fold.go), the newest last, each label its own. The paste unfolded into the prompt to read and edit, nil for
	// none, and the prompt as it read when that span was last placed on it
	folded     []Chip
	unfolded   *foldSpan
	unfoldedAt string
	// When the user last changed the prompt, zero before they did
	typedAt time.Time
	// note caches the hint rows above the prompt.
	note noteShot
}

// Rows of the line above the prompt as last laid out, with the words, the width and the theme they were laid out for
type noteShot struct {
	ok     bool
	text   string
	w      int
	themed uint64
	rows   []string
}

// When the user last changed the prompt by an edit of theirs, zero before they did: whoever rings the terminal's bell holds it while they
// type in the window
func (c *Composer) TypedAt() time.Time { return c.typedAt }

// What the input was last fitted for: the width beside the send button, the theme its prompt mark is set in, its focus, the rows it keeps
// while it holds less and the place of the cursor, whose rows fitting scrolls into view. The input wraps its text again on its own with
// every change of the text but the deletion of a selection, which fits it again, so a frame that changed none of these leaves the wrapping
// as it is
type inputFit struct {
	ok        bool
	iw        int
	themed    uint64
	focused   bool
	minRows   int
	line, col int
}

// What the send button is painted for: the theme, whether the session is out of reach, whether a reply runs, whether the prompt is empty
// and the step of its pulse, zero while it does not pulse
type buttonKey struct {
	themed               uint64
	offline, busy, empty bool
	phase                int
}

// Send button as last painted, the cells it takes and what it was painted for
type buttonShot struct {
	ok    bool
	key   buttonKey
	label string
	width int
}

// Steps of the pulse of the send button each second
const pulseRate = 12

// What the rows of the input were drawn for: the size, the text with the caret, the scroll and the selection of the input, whether it has
// the focus, what an empty prompt says, the search line and the theme
type inputKey struct {
	w, h, iw                  int
	value                     string
	line, col, scroll, height int
	focused                   bool
	from, to                  textarea.Position
	selected                  bool
	hint                      string
	search                    bool
	label, query              string
	caret                     int
	themed                    uint64
}

// Rows of the input as last drawn, fitted to the width beside the send button, the rows scrolled off above them, and the cursor of the
// input as it stood then, nil while it had none
type inputShot struct {
	ok     bool
	key    inputKey
	rows   []string
	cut    int
	cursor *tea.Cursor
}

// Completion popup as last drawn, for the candidates offered, the one highlighted, the width and the theme
type popupShot struct {
	ok     bool
	comp   *completion
	idx    int
	w      int
	themed uint64
	rows   []string
}

// File the draft of a session is kept in under dir
func DraftPath(dir, sessionID string) string {
	return filepath.Join(dir, "drafts", sessionID+".json")
}

// Builds a composer on the keymap keeping the drafts of the sessions it binds under dir, none when empty, completing paths against base
func NewComposer(t theme.Theme, km *keys.Map, dir string, base func() string) *Composer {
	ta := textarea.New()
	ta.Prompt = promptMark(t)
	ta.Placeholder = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.DynamicHeight = true
	ta.MinHeight = minInputRows
	ta.MaxHeight = maxInputRows
	ta.SetHeight(minInputRows)
	ta.SetVirtualCursor(false)
	c := &Composer{ta: ta, baseDir: base, keys: km, dir: dir, minRows: minInputRows}
	c.Rebind()
	c.SetTheme(t)
	c.last = c.ta.Value()
	return c
}

// Directory the drafts of the bound sessions are kept under, empty keeping them in memory
func (c *Composer) SetDraftDir(dir string) { c.dir = dir }

// Binds the prompt to a session: text typed before any session was bound moves to it, a prompt bound to another session keeps its draft there and
// takes the draft of the new one
func (c *Composer) Bind(sessionID string) tea.Cmd {
	prev := c.SessionID
	c.SessionID = sessionID
	if c.dir == "" || sessionID == prev {
		return nil
	}
	old := c.draftPath
	c.draftPath = ""
	if sessionID != "" {
		c.draftPath = DraftPath(c.dir, sessionID)
	}
	if (prev == "" || old == "") && strings.TrimSpace(c.ta.Value()) != "" {
		c.last = ""
		return c.persist()
	}
	c.leaveRing()
	c.forget()
	c.revision++
	c.comp, c.search = nil, nil
	c.ta.SetValue("")
	// The files attached to the prompt stay with the draft of the session they were attached in, which keeps them. Those read for the
	// prompt of this session after it left come back to it
	c.attachments, c.reading = nil, nil
	c.last, c.lastFiles = "", nil
	parked := c.away[sessionID]
	delete(c.away, sessionID)
	return c.loadDraft(parked)
}

// What a composer read off the UI loop, such as the draft of the session it bound or an image to attach, which the card that holds the
// composer hands back to its Update so it is taken on the UI loop
type ComposerMsg struct {
	composer *Composer
	apply    func() tea.Cmd
}

// Reads the draft of the bound session off the UI loop, its text and the files attached to it put into the prompt once read unless the
// prompt was typed into, given a file or bound elsewhere meanwhile. Then the files read for this session's prompt after it left are
// attached to it, or wait for it again when it left once more
func (c *Composer) loadDraft(parked []attachment) tea.Cmd {
	path, session, revision := c.draftPath, c.SessionID, c.revision
	if path == "" {
		c.attachments = append(c.attachments, parked...)
		return nil
	}
	return func() tea.Msg {
		entry, ok := readDraft(path)
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if c.SessionID != session {
				if len(parked) > 0 {
					if c.away == nil {
						c.away = map[string][]attachment{}
					}
					c.away[session] = append(c.away[session], parked...)
				}
				return nil
			}
			var cmd tea.Cmd
			if ok && c.revision == revision && c.ta.Value() == "" && len(c.attachments) == 0 {
				c.ta.SetValue(entry.Text)
				c.ta.MoveToEnd()
				c.last, c.lastFiles = c.ta.Value(), attachedPaths(entry.Chips)
				cmd = c.recalled(entry)
			}
			if len(parked) == 0 {
				return cmd
			}
			c.attachments = append(c.attachments, parked...)
			return tea.Batch(cmd, c.persist())
		}}
	}
}

// Draft kept in the file, false when there is none
func readDraft(path string) (Entry, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, false
	}
	var e Entry
	if json.Unmarshal(data, &e) != nil {
		return Entry{}, false
	}
	return e, true
}

// Rebuilds the editing bindings of the input from the keymap, every other key only typing text
func (c *Composer) Rebind() { c.ta.KeyMap = editingKeys(c.keys) }

// Text editing bindings of the multi line input, taken from the text context of the keymap every field shares, and the row moves of the prompt
func editingKeys(km *keys.Map) textarea.KeyMap {
	bind := func(id string) key.Binding {
		var spelled []string
		for _, chord := range km.Keys(id) {
			spelled = append(spelled, keys.Press(chord).String())
		}
		if len(spelled) == 0 {
			return key.Binding{}
		}
		return key.NewBinding(key.WithKeys(spelled...))
	}
	return textarea.KeyMap{
		CharacterBackward:       bind("text.left"),
		CharacterForward:        bind("text.right"),
		WordBackward:            bind("text.word.left"),
		WordForward:             bind("text.word.right"),
		LinePrevious:            bind("composer.up"),
		LineNext:                bind("composer.down"),
		LineStart:               bind("text.line.start"),
		LineEnd:                 bind("text.line.end"),
		DeleteCharacterBackward: bind("text.delete.back"),
		DeleteCharacterForward:  bind("text.delete.forward"),
		DeleteWordBackward:      bind("text.delete.word.back"),
		DeleteWordForward:       bind("text.delete.word.forward"),
		DeleteBeforeCursor:      bind("text.delete.line.before"),
		DeleteAfterCursor:       bind("text.delete.line.after"),
		SelectAll:               bind("text.select.all"),
		SelectCharacterBackward: bind("text.select.left"),
		SelectCharacterForward:  bind("text.select.right"),
		SelectWordBackward:      bind("text.select.word.left"),
		SelectWordForward:       bind("text.select.word.right"),
		SelectLineUp:            bind("text.select.up"),
		SelectLineDown:          bind("text.select.down"),
		CopySelection:           bind("text.copy"),
		Paste:                   bind("text.paste"),
	}
}

// promptMark returns the prompt's mark in the mark column with the blanks that bring the text after it to space.Lead.
func promptMark(t theme.Theme) string {
	return t.Glyphs.Prompt + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(t.Glyphs.Prompt), 1))
}

// Paints the input with the theme, the prompt mark on the first row only so a long prompt never reads as several
func (c *Composer) SetTheme(t theme.Theme) {
	c.ta.SetStyles(editorStyles(t))
	c.theme = t
	c.themed++
	mark := promptMark(t)
	c.ta.Prompt = mark
	width := ansi.StringWidth(mark)
	c.ta.SetPromptFunc(width, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return mark
		}
		return strings.Repeat(" ", width)
	})
}

// Styles of a multi line input in the theme, the cursor line left plain
func editorStyles(t theme.Theme) textarea.Styles {
	st := textarea.DefaultDarkStyles()
	if t.Name == "light" {
		st = textarea.DefaultLightStyles()
	}
	st.Focused.Prompt = st.Focused.Prompt.Foreground(t.Accent)
	st.Focused.Text = st.Focused.Text.Foreground(t.Text)
	st.Focused.CursorLine = lipgloss.NewStyle()
	st.Focused.Base = lipgloss.NewStyle()
	st.Focused.EndOfBuffer = lipgloss.NewStyle().Foreground(t.Surface)
	st.Blurred.Prompt = st.Blurred.Prompt.Foreground(t.TextDim)
	st.Blurred.Text = st.Blurred.Text.Foreground(t.Text)
	st.Blurred.Base = lipgloss.NewStyle()
	st.Blurred.EndOfBuffer = lipgloss.NewStyle().Foreground(t.Surface)
	return st
}

// Tells the send button whether a run is going, so it offers to steer it
func (c *Composer) SetBusy(on bool) { c.busy = on }

// Pulses the send button while a reply runs, reporting whether the button looks different, so its owner draws again only for a frame that
// moved it: nothing moves while no reply runs, while the session is out of reach or in a plain theme, nor for zero seconds
func (c *Composer) Animate(dt float64) bool {
	if !c.Awake() {
		c.pulse = 0
		return false
	}
	c.pulse += dt
	if step := int(c.pulse * pulseRate); step != c.Phase {
		c.Phase = step
		return true
	}
	return false
}

// Whether the send button pulses, so its owner keeps the frames coming
func (c *Composer) Awake() bool { return c.busy && !c.Offline && !c.theme.Plain }

// Text typed so far
func (c *Composer) Value() string { return c.ta.Value() }

// Number that changes whenever the draft is replaced as a whole, by a send, a recall, a search, a session switch or the app setting it, so work
// started for an older draft can tell it is stale
func (c *Composer) Revision() int { return c.revision }

// Replaces the text with the cursor at its end, the completion popup closed until the app offers again and a recalled entry left for the draft slot
func (c *Composer) SetValue(text string) tea.Cmd {
	c.revision++
	c.forget()
	c.ta.SetValue(text)
	c.ta.MoveToEnd()
	c.comp = nil
	c.leaveRing()
	return c.persist()
}

// Replaces the text with the cursor at a rune offset of it, otherwise as SetValue does
func (c *Composer) SetValueAt(text string, offset int) tea.Cmd {
	c.revision++
	c.forget()
	c.restore(composerSnap{value: text, cursor: offset})
	c.comp = nil
	c.leaveRing()
	return c.persist()
}

// Inserts text at the cursor as if typed
func (c *Composer) Insert(text string) tea.Cmd {
	before := c.snap()
	c.ta.InsertString(text)
	c.tracked(before)
	c.follow()
	return c.persist()
}

// Inserts text at the end of the prompt, the cursor following it
func (c *Composer) Append(text string) tea.Cmd {
	c.ta.MoveToEnd()
	return c.Insert(text)
}

// Span of prompt text a user selected
type Selection struct {
	Text       string
	start, end textarea.Position
}

// Selected span of the prompt, false when nothing is selected
func (c *Composer) Selection() (Selection, bool) {
	start, end, ok := c.ta.Selection()
	if !ok {
		return Selection{}, false
	}
	return Selection{Text: c.ta.SelectedText(), start: start, end: end}, true
}

// Removes the span when it is still the one selected, as a cut does once the clipboard holds its text
func (c *Composer) Cut(span Selection) tea.Cmd {
	now, ok := c.Selection()
	if !ok || now != span {
		return nil
	}
	before := c.snap()
	c.ta.DeleteSelection()
	// Deleting a selection is the one change of the text the input does not wrap again on its own, so it is fitted again
	c.fitted.ok = false
	c.tracked(before)
	return c.persist()
}

// Reports whether a cell of the composer shows the text of the input, where a press places the cursor and a drag selects
func (c *Composer) Holds(x, y int) bool {
	right := c.width
	if c.button.w > 0 {
		right = c.button.x - 1
	}
	return x >= 0 && x < right && y >= c.button.y && y < c.button.y+c.shown
}

// Cell of the text area at which the grapheme drawn on a cell of the composer starts. The text area places a cell rune by rune, which lands
// inside an emoji joined from several or between a letter and its marks, so the row is walked grapheme by grapheme here
func (c *Composer) cell(x, y int) (int, int) {
	y += c.cut - c.button.y
	gutter := ansi.StringWidth(c.ta.Prompt)
	first, last := c.ta.PositionAt(gutter, y), c.ta.PositionAt(gutter+c.width, y)
	lines := strings.Split(c.ta.Value(), "\n")
	if first.Row != last.Row || first.Row >= len(lines) {
		return x, y
	}
	line := []rune(lines[first.Row])
	if first.Col > last.Col || last.Col > len(line) {
		return x, y
	}
	row, col, cells := line[first.Col:last.Col], 0, 0
	for _, stop := range graphemeStops(row)[1:] {
		wide := ansi.StringWidth(string(row[col:stop]))
		if cells+wide > x-gutter {
			break
		}
		col, cells = stop, cells+wide
	}
	at := gutter
	for _, r := range row[:col] {
		at += ansi.StringWidth(string(r))
	}
	return at, y
}

// Starts a selection at a cell of the composer, the cursor going to the grapheme drawn there
func (c *Composer) Press(x, y int) {
	x, y = c.cell(x, y)
	c.ta.BeginSelection(x, y)
}

// Extends the selection a press started to a cell of the composer
func (c *Composer) Drag(x, y int) {
	x, y = c.cell(x, y)
	c.ta.ExtendSelection(x, y)
}

// Ends the selection a press started, a press and release on one place leaving the cursor there with nothing selected
func (c *Composer) Release() { c.ta.EndSelection() }

// Selects the whole prompt
func (c *Composer) SelectAll() { c.ta.SelectAll() }

// CopySelection copies the prompt's selected text, and reports false when nothing is selected.
func (c *Composer) CopySelection() (tea.Cmd, bool) {
	if !c.ta.HasSelection() {
		return nil, false
	}
	text := c.ta.SelectedText()
	n := strings.Count(text, "\n") + 1
	return tea.Batch(clip.Copy(text), wm.Notify(lang.N(n, "Copied %d line.", "Copied %d lines.", n), wm.Success)), true
}

// Place of the cursor in the prompt, counted in runes from its start
func (c *Composer) Offset() int { return c.snap().cursor }

// Reports whether an up key leaves the prompt, it being empty or the cursor on its first screen row with nothing selected
func (c *Composer) AtTop() bool {
	return c.ta.Value() == "" || (!c.ta.HasSelection() && c.ta.Line() == 0 && c.ta.LineInfo().RowOffset == 0)
}

// Reports whether a down key leaves the prompt, it being empty or the cursor on its last screen row with nothing selected
func (c *Composer) AtBottom() bool {
	info := c.ta.LineInfo()
	return c.ta.Value() == "" || (!c.ta.HasSelection() && c.ta.Line() == c.ta.LineCount()-1 && info.RowOffset >= info.Height-1)
}

// Drops the selection, the text left as it is
func (c *Composer) ClearSelection() { c.ta.ClearSelection() }

// Leaves a recalled history entry for the unsent draft and the files attached to it, what was typed into the entry kept for when it comes
// back. The draft is in hand, so nothing is read for it
func (c *Composer) BackToDraft() {
	if c.recalling() {
		c.recall(len(c.ring) - c.cursor)
	}
}

// Whether the prompt shows a history entry rather than the draft
func (c *Composer) recalling() bool { return c.ring != nil && c.cursor < len(c.ring) }

// Position in the history while recalling, false at the unsent draft
func (c *Composer) Recalling() (int, bool) { return c.cursor, c.recalling() }

// Texts the prompt keeps out of view while it shows another slot, the draft and the edited history entries, whose chips must stay
func (c *Composer) Kept() []string {
	if c.ring == nil {
		return nil
	}
	out := []string{c.draft}
	for _, e := range c.edits {
		out = append(out, e)
	}
	return out
}

// Forgets the ring and its edits, the prompt in view becoming the draft
func (c *Composer) leaveRing() {
	c.ring, c.edits, c.draft, c.cursor, c.draftFiles = nil, nil, "", 0, nil
}

// Files attached to the next message
func (c *Composer) Attachments() []string {
	out := make([]string, 0, len(c.attachments))
	for _, a := range c.attachments {
		out = append(out, a.Path)
	}
	return out
}

// Popup of the candidates offered for exactly the text typed now, nil while the text moved on and the next answer is awaited
func (c *Composer) live() *completion {
	if c.comp != nil && c.comp.value != c.ta.Value() {
		return nil
	}
	return c.comp
}

// Whether the prompt is a slash command name still being typed, where enter takes the highlighted command
func (c *Composer) namingCommand() bool {
	v := c.ta.Value()
	return strings.HasPrefix(v, "/") && !strings.ContainsAny(v, " \n")
}

// Candidates shown in the popup, nil when it is closed
func (c *Composer) Completions() []string {
	if c.live() == nil {
		return nil
	}
	return append([]string(nil), c.comp.items...)
}

// Reports whether the completion popup takes keys for the text typed now, a popup that only informs taking none
func (c *Composer) Completing() bool {
	comp := c.live()
	return comp != nil && !comp.info
}

// Shows the candidates the app found for a prompt text, none closing the popup. The first one is highlighted, unless the popup already
// showed this text and its highlighted row is offered again, which keeps the highlight. An answer for a text no longer typed is dropped.
// The list on screen follows the typing on its own until the answer for the current text replaces it
func (c *Composer) Offer(value string, offers []Offer, replace int) {
	if value != c.ta.Value() {
		return
	}
	if len(offers) == 0 || value == c.quiet {
		c.comp = nil
		return
	}
	c.quiet = ""
	prev := c.live()
	comp := &completion{value: value, replace: replace, info: true}
	for _, o := range offers {
		label := o.Display
		switch label {
		case "":
			label = o.Text
		case Loading:
			label = lang.T(Loading)
		}
		comp.items = append(comp.items, label)
		comp.descs = append(comp.descs, o.Meta)
		comp.texts = append(comp.texts, o.Text)
		comp.groups = append(comp.groups, o.Group)
		comp.info = comp.info && o.Text == ""
	}
	if prev != nil && prev.replace == replace && prev.idx < len(prev.items) {
		for i := range comp.items {
			if comp.items[i] == prev.items[prev.idx] && comp.texts[i] == prev.texts[prev.idx] {
				comp.idx, comp.moved = i, prev.moved
				break
			}
		}
	}
	c.comp = comp
}

// Keeps the popup true to the text typed now: typing on past the text it answered narrows its rows to those the new word still matches, any
// other change closes it until the app offers again, so a row for older text is never drawn
func (c *Composer) follow() {
	comp := c.comp
	value := c.ta.Value()
	if comp == nil || comp.value == value {
		return
	}
	if comp.info || !strings.HasPrefix(value, comp.value) || comp.replace > utf8.RuneCountInString(value) {
		c.comp = nil
		return
	}
	word := strings.ToLower(strings.TrimPrefix(string([]rune(value)[comp.replace:]), "/"))
	kept := &completion{value: value, replace: comp.replace}
	for i, text := range comp.texts {
		if !subsequence(word, strings.ToLower(strings.TrimPrefix(text, "/"))) && !subsequence(word, strings.ToLower(ansi.Strip(comp.items[i]))) {
			continue
		}
		kept.items = append(kept.items, comp.items[i])
		kept.descs = append(kept.descs, comp.descs[i])
		kept.texts = append(kept.texts, text)
		kept.groups = append(kept.groups, comp.groups[i])
	}
	if len(kept.items) == 0 {
		c.comp = nil
		return
	}
	c.comp = kept
}

// Whether every rune of the word appears in the text in order
func subsequence(word, text string) bool {
	runes := []rune(text)
	i := 0
	for _, r := range word {
		for i < len(runes) && runes[i] != r {
			i++
		}
		if i == len(runes) {
			return false
		}
		i++
	}
	return true
}

// Sets the rows the prompt keeps while it holds less, one on a small terminal where every row counts
func (c *Composer) SetMinRows(n int) {
	n = min(max(n, 1), maxInputRows)
	if c.minRows == n {
		return
	}
	c.minRows = n
	c.ta.MinHeight = n
}

// Rows the composer wants at the width it was last fitted to: the rows the line above the prompt wraps to, then the input, two rows at least
// unless set lower, growing with the wrapped text only. The completion popup floats over the rows above the composer (see Popup) so opening,
// narrowing or closing it never moves the layout
func (c *Composer) Height() int {
	return max(c.ta.Height(), c.minRows) + len(c.noteRows(c.width))
}

// Reports whether the input is empty with nothing attached
func (c *Composer) Empty() bool {
	return strings.TrimSpace(c.ta.Value()) == "" && len(c.attachments) == 0
}

// Moves the input focus with the card focus
func (c *Composer) SetFocus(on bool) tea.Cmd {
	c.focused = on
	if on {
		return c.ta.Focus()
	}
	c.ta.Blur()
	c.comp = nil
	return nil
}

// Takes pasted text and typed keys the keymap left unbound, which only ever insert their text
func (c *Composer) Update(msg tea.Msg) tea.Cmd {
	// What the composer runs of its owner's as it takes what it read off the UI loop may change what cards show
	if _, read := msg.(ComposerMsg); read {
		Stir()
	}
	switch msg := msg.(type) {
	case ComposerMsg:
		if msg.composer != c || msg.apply == nil {
			return nil
		}
		return msg.apply()
	case tea.PasteMsg:
		if c.search != nil {
			c.searchTyped(msg)
			return nil
		}
		if c.Drops {
			if cmd, image := c.pastedImage(msg); image {
				return cmd
			}
		}
		if c.Drops && filedrop.Looks(msg.Content) {
			return c.drop(msg)
		}
		// A long paste goes in as a chip that stands for it
		if c.folds(msg.Content) {
			before := c.snap()
			if c.ta.HasSelection() {
				c.ta.DeleteSelection()
			}
			return c.foldAt(msg.Content, before)
		}
		before := c.snap()
		var cmd tea.Cmd
		c.ta, cmd = c.ta.Update(msg)
		c.tracked(before)
		c.follow()
		return tea.Batch(cmd, c.persist())
	case tea.ClipboardMsg:
		// The terminal's answer to the paste key of the search query, which asked the terminal for its clipboard
		if c.search != nil {
			c.searchTyped(msg)
		}
		return nil
	case tea.KeyPressMsg:
		if c.search != nil {
			c.searchTyped(msg)
			return nil
		}
		if msg.Text == "" {
			return nil
		}
		before := c.snap()
		var cmd tea.Cmd
		c.ta, cmd = c.ta.Update(msg)
		c.tracked(before)
		c.follow()
		return tea.Batch(cmd, c.persist())
	}
	return nil
}

// Sends the prompt as it is typed, whatever the completion popup offers. A line ending in a backslash breaks there instead
func (c *Composer) Send() tea.Cmd {
	c.comp = nil
	if c.escaped() {
		before := c.snap()
		c.breakLine()
		c.tracked(before)
		return c.persist()
	}
	return c.submit()
}

// Carries out a keymap action of the prompt or its completion popup, which may run the owner's callbacks and so change what cards show
func (c *Composer) Action(id string) tea.Cmd {
	Stir()
	if c.search != nil {
		// A search that ends with the action hands it on, with what keeping its match needs
		cmd, used := c.SearchKey(id)
		if used {
			return cmd
		}
		return tea.Batch(cmd, c.action(id))
	}
	return c.action(id)
}

// Carries out a keymap action of the prompt or its completion popup while no search runs
func (c *Composer) action(id string) tea.Cmd {
	if c.live() != nil && !c.comp.info {
		switch id {
		case "complete.next":
			c.comp.idx = (c.comp.idx + 1) % len(c.comp.items)
			c.comp.moved = true
			return nil
		case "complete.prev":
			c.comp.idx = (c.comp.idx - 1 + len(c.comp.items)) % len(c.comp.items)
			c.comp.moved = true
			return nil
		case "composer.send":
			if c.Apply != nil && (c.comp.moved || c.namingCommand()) {
				return c.Apply(c.comp.texts[c.comp.idx], c.comp.replace)
			}
			c.comp = nil
		case "complete.accept":
			if c.Apply == nil {
				return nil
			}
			return c.Apply(c.comp.texts[c.comp.idx], c.comp.replace)
		case "complete.close":
			c.quiet = c.ta.Value()
			c.comp = nil
			return nil
		}
	}
	switch id {
	case "composer.history.prev":
		return c.recall(-1)
	case "composer.history.next":
		return c.recall(1)
	case "composer.history.search":
		c.startSearch()
		return nil
	case "composer.send":
		return c.Send()
	case "text.undo", "text.redo":
		if id == "text.undo" {
			c.swap(&c.undo, &c.redo)
		} else {
			c.swap(&c.redo, &c.undo)
		}
		c.follow()
		return c.persist()
	case "text.newline":
		return c.Insert("\n")
	case "composer.up":
		if c.AtTop() {
			return c.recall(-1)
		}
	case "composer.down":
		if c.AtBottom() {
			return c.recall(1)
		}
	case "composer.stash":
		return c.pressStash()
	case "composer.fold":
		cmd, _ := c.TogglePaste()
		return cmd
	case "stash.up", "stash.down", "stash.restore", "stash.delete", "stash.close":
		return c.stashKey(id)
	case "composer.attachments.clear":
		c.attachments = nil
		return tea.Batch(c.persist(), wm.Notify(lang.T("Removed the attached images."), wm.Info))
	case "text.copy":
		if c.ta.HasSelection() {
			return clip.Copy(c.ta.SelectedText())
		}
		return nil
	case "text.paste":
		return c.paste()
	}
	if !strings.HasPrefix(id, "text.") && id != "composer.up" && id != "composer.down" {
		return nil
	}
	// A label, the chip of a paste or that of an image, is moved over and deleted as one whole
	if cmd, whole := c.atomic(id); whole {
		return cmd
	}
	press := keys.Press(c.keys.First(id))
	if press.Code == 0 {
		return nil
	}
	before := c.snap()
	var cmds []tea.Cmd
	for range c.graphemeSteps(id) {
		var cmd tea.Cmd
		c.ta, cmd = c.ta.Update(press)
		cmds = append(cmds, cmd)
	}
	c.settle(id)
	c.tracked(before)
	c.follow()
	return tea.Batch(append(cmds, c.persist())...)
}

// Reads the clipboard off the UI loop through the program of the system, what it holds going in at the cursor as a paste does, a selection
// giving way to it. What was read comes back as what the composer read off the UI loop, which its owner hands it as it hands the rest. A
// clipboard that holds no text a person meant, such as one holding an image, has its image attached where the app takes drops
func (c *Composer) paste() tea.Cmd {
	return func() tea.Msg {
		read := textarea.Paste()
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			before := c.snap()
			var cmd tea.Cmd
			c.ta, cmd = c.ta.Update(read)
			if c.Drops && !c.pastedText(before) {
				c.restore(before)
				return c.clipboardImage(false)
			}
			// A long paste goes in as a chip that stands for it, in place of the text the paste put in
			start, end := inserted(before.value, c.ta.Value())
			if runes := []rune(c.ta.Value()); c.folds(string(runes[start:end])) {
				c.restore(composerSnap{value: string(runes[:start]) + string(runes[end:]), cursor: start})
				return tea.Batch(cmd, c.foldAt(string(runes[start:end]), before))
			}
			c.tracked(before)
			c.follow()
			return tea.Batch(cmd, c.persist())
		}}
	}
}

// Rune offsets at which the grapheme clusters of a line start, the length of the line last
func graphemeStops(line []rune) []int {
	stops := []int{0}
	for rest := string(line); rest != ""; {
		cluster, _ := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
		if cluster == "" {
			break
		}
		stops = append(stops, stops[len(stops)-1]+utf8.RuneCountInString(cluster))
		rest = rest[len(cluster):]
	}
	return stops
}

// Line the cursor is on as runes and the cursor column in it
func (c *Composer) cursorLine() ([]rune, int) {
	lines := strings.Split(c.ta.Value(), "\n")
	line := []rune(lines[min(c.ta.Line(), len(lines)-1)])
	return line, min(c.ta.Column(), len(line))
}

// Rune steps of the input a key takes so that it crosses the whole grapheme beside the cursor, a letter with its combining marks or an emoji joined
// from several, one step for every key that moves or deletes by something else
func (c *Composer) graphemeSteps(id string) int {
	line, col := c.cursorLine()
	stops := graphemeStops(line)
	switch id {
	case "text.delete.back", "text.delete.forward":
		if c.ta.HasSelection() {
			return 1
		}
	}
	switch id {
	case "text.left", "text.select.left", "text.delete.back":
		for i := len(stops) - 1; i >= 0 && col > 0; i-- {
			if stops[i] < col {
				return col - stops[i]
			}
		}
	case "text.right", "text.select.right", "text.delete.forward":
		for _, stop := range stops {
			if stop > col {
				return stop - col
			}
		}
	}
	return 1
}

// Brings a cursor a line move left inside a grapheme back to the start of that grapheme, a selection being extended following it
func (c *Composer) settle(id string) {
	switch id {
	case "composer.up", "composer.down", "text.select.up", "text.select.down":
	default:
		return
	}
	line, col := c.cursorLine()
	start := 0
	for _, stop := range graphemeStops(line) {
		if stop <= col {
			start = stop
		}
	}
	switch {
	case start == col:
	case strings.HasPrefix(id, "text.select."):
		back := keys.Press(c.keys.First("text.select.left"))
		for ; back.Code != 0 && col > start; col-- {
			c.ta, _ = c.ta.Update(back)
		}
	default:
		c.ta.SetCursorColumn(start)
	}
}

// Prompt text and cursor offset now
func (c *Composer) snap() composerSnap {
	lines := strings.Split(c.ta.Value(), "\n")
	row := min(c.ta.Line(), len(lines)-1)
	off := 0
	for _, line := range lines[:row] {
		off += utf8.RuneCountInString(line) + 1
	}
	return composerSnap{value: c.ta.Value(), cursor: off + min(c.ta.Column(), utf8.RuneCountInString(lines[row]))}
}

// Puts the prompt back to a snapshot with the cursor at its offset
func (c *Composer) restore(s composerSnap) {
	c.ta.SetValue(s.value)
	lines := strings.Split(s.value, "\n")
	row, col := 0, s.cursor
	for row < len(lines)-1 && col > utf8.RuneCountInString(lines[row]) {
		col -= utf8.RuneCountInString(lines[row]) + 1
		row++
	}
	c.ta.MoveToBegin()
	for c.ta.Line() < row {
		line, at := c.ta.Line(), c.ta.Column()
		c.ta.CursorDown()
		if c.ta.Line() == line && c.ta.Column() == at {
			break
		}
	}
	c.ta.SetCursorColumn(col)
}

// Records the prompt before a changing edit on the undo trail and drops the redo trail. An edited history entry stays the one in view
func (c *Composer) tracked(before composerSnap) {
	if c.ta.Value() == before.value {
		return
	}
	c.undo = keptSnaps(append(c.undo, before))
	c.redo = nil
	c.typedAt = time.Now()
	// A paste unfolded into the prompt is kept on its text edit by edit
	c.followUnfolded()
}

// Newest edits of a trail within the most edits and bytes it keeps, the newest one always, those let go of cleared so their text is freed
func keptSnaps(trail []composerSnap) []composerSnap {
	from, size := len(trail)-1, len(trail[len(trail)-1].value)
	for from > 0 && len(trail)-from < undoLimit && size+len(trail[from-1].value) <= undoBytes {
		from--
		size += len(trail[from].value)
	}
	clear(trail[:from])
	return trail[from:]
}

// Drops both trails when the prompt is replaced from outside the typing, and the paste unfolded into it with them
func (c *Composer) forget() { c.undo, c.redo, c.unfolded = nil, nil, nil }

// Steps back or forward one edit, the prompt left behind recorded on the other trail
func (c *Composer) swap(from, to *[]composerSnap) {
	n := len(*from)
	if n == 0 {
		return
	}
	entry := (*from)[n-1]
	*from = (*from)[:n-1]
	*to = append(*to, c.snap())
	c.restore(entry)
}

// Turns the backslash before the cursor into a line break, leaving the cursor at the start of the new line
func (c *Composer) breakLine() {
	lines := strings.Split(c.ta.Value(), "\n")
	row := min(c.ta.Line(), len(lines)-1)
	runes := []rune(lines[row])
	col := min(c.ta.Column(), len(runes))
	lines[row] = string(runes[:col-1])
	lines = append(lines[:row+1], append([]string{string(runes[col:])}, lines[row+1:]...)...)
	c.ta.SetValue(strings.Join(lines, "\n"))
	c.ta.MoveToBegin()
	for c.ta.Line() < row+1 {
		line, col := c.ta.Line(), c.ta.Column()
		c.ta.CursorDown()
		if c.ta.Line() == line && c.ta.Column() == col {
			break
		}
	}
	c.ta.CursorStart()
}

// Reports whether the bound session keeps nothing typed on disk
func (c *Composer) ghost() bool { return c.Volatile != nil && c.Volatile() }

// Entry of a prompt text with the chips its labels stand for and the files attached to it, the session and the folder it is typed in
func (c *Composer) entry(text string, files []attachment) Entry {
	return Entry{Text: text, Chips: c.chipsOf(text, files), Session: c.SessionID, Cwd: c.base(), At: time.Now().UnixMilli()}
}

// Writes the draft of the bound session to disk when its text or the files attached to it changed, the draft slot only, a recalled entry
// in view leaving it as it was
func (c *Composer) persist() tea.Cmd {
	v, files := c.ta.Value(), c.attachments
	if c.recalling() {
		v, files = c.draft, c.draftFiles
	}
	chips := c.chipsOf("", files)
	paths := attachedPaths(chips)
	if v == c.last && slices.Equal(paths, c.lastFiles) {
		return nil
	}
	c.last, c.lastFiles = v, paths
	if c.draftPath == "" || c.ghost() {
		return nil
	}
	if strings.TrimSpace(v) == "" && len(files) == 0 {
		return c.drafts.keep(c.draftPath, nil)
	}
	data, err := json.Marshal(c.entry(v, files))
	if err != nil {
		return nil
	}
	return c.drafts.keep(c.draftPath, data)
}

// Writer of the drafts of a composer off the UI loop, one write at a time, so the text typed last is the one left on disk however fast it
// comes and in whatever order the writes run
type drafts struct {
	mu sync.Mutex
	// Draft waiting for each file, nil for one to remove
	pending map[string][]byte
	write   sync.Mutex
}

// Keeps the draft for the file, nil removing it: the write that takes it runs off the UI loop and says only why it failed
func (d *drafts) keep(path string, data []byte) tea.Cmd {
	d.mu.Lock()
	if d.pending == nil {
		d.pending = map[string][]byte{}
	}
	d.pending[path] = data
	d.mu.Unlock()
	return func() tea.Msg {
		d.write.Lock()
		defer d.write.Unlock()
		d.mu.Lock()
		data, waiting := d.pending[path]
		delete(d.pending, path)
		d.mu.Unlock()
		switch {
		case !waiting:
			return nil
		case data == nil:
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return wm.Notify(lang.Error(err), wm.Warn)()
			}
		default:
			if err := fsx.Write(path, data, 0o600); err != nil {
				return wm.Notify(lang.Error(err), wm.Warn)()
			}
		}
		return nil
	}
}

// Adds a sent prompt with the files it took to the shared history, keeping nothing while the session is ghost
func (c *Composer) remember(text string, files []attachment) {
	if c.ghost() || c.History == nil {
		return
	}
	c.History.Add(c.entry(text, files))
}

// Moves through the history ring by d, clamped at both ends with the unsent draft past the newest, an older entry opening at its end and a newer at
// its start. The ring is read from the store when recall leaves the draft. An entry brings the files it was sent with, the draft its own
// again, and the command reads the files of an entry again
func (c *Composer) recall(d int) tea.Cmd {
	if c.ring != nil && !c.recalling() && len(c.edits) == 0 {
		c.ring = nil
	}
	if c.ring == nil {
		if d > 0 || c.History == nil {
			return nil
		}
		c.draft = c.ta.Value()
		c.ring = c.History.Entries()
		c.cursor = len(c.ring)
		if len(c.ring) == 0 {
			c.ring = nil
			return nil
		}
	}
	c.keepSlot()
	next := min(max(c.cursor+d, 0), len(c.ring))
	if next == c.cursor {
		return nil
	}
	c.cursor = next
	c.forget()
	c.revision++
	c.ta.SetValue(c.slotText(next))
	c.comp, c.quiet = nil, c.ta.Value()
	if d > 0 && next < len(c.ring) {
		c.ta.MoveToBegin()
	} else {
		c.ta.MoveToEnd()
	}
	if next < len(c.ring) {
		return c.recalled(c.ring[next])
	}
	c.attachments = c.draftFiles
	return nil
}

// Keeps the text in view in the slot it came from, the draft with the files attached to it or an edited history entry
func (c *Composer) keepSlot() {
	v := c.ta.Value()
	if c.cursor >= len(c.ring) {
		c.draft, c.draftFiles = v, c.attachments
		return
	}
	if v == c.ring[c.cursor].Text {
		delete(c.edits, c.cursor)
		return
	}
	if c.edits == nil {
		c.edits = map[int]string{}
	}
	c.edits[c.cursor] = v
}

// Text of a ring slot as last left, the draft past the newest
func (c *Composer) slotText(i int) string {
	if i >= len(c.ring) {
		return c.draft
	}
	if e, ok := c.edits[i]; ok {
		return e
	}
	return c.ring[i].Text
}

// Parses the text into a message or a command and resets the input
func (c *Composer) submit() tea.Cmd {
	if c.Sending != nil {
		c.Sending()
	}
	text := strings.TrimSpace(c.ta.Value())
	if text == "" && len(c.attachments) == 0 {
		return nil
	}
	// A message takes the files attached to the prompt, and the history keeps them with it. A command leaves them attached to the prompt
	message := c.Literal || !strings.HasPrefix(text, "/")
	var attached []attachment
	if message {
		attached, c.attachments = c.attachments, nil
	}
	c.remember(text, attached)
	// The chips of pastes the line shows go with it, expanded as it is sent, and the prompt keeps none past it
	chips := c.pastesIn(text)
	sent, shown := expanded(text, chips)
	c.folded = nil
	c.leaveRing()
	c.forget()
	c.revision++
	c.ta.Reset()
	c.comp = nil
	c.quiet = ""
	cmd := c.persist()
	// The prompt put aside last comes back once the line went, where the setting asks, after the line took its own images
	back := func(sent tea.Cmd) tea.Cmd {
		if !c.returning() || c.stash.Len() == 0 {
			return sent
		}
		entry, _ := c.stash.Pop(0)
		return tea.Batch(sent, c.bringBack(entry))
	}
	id := c.SessionID
	if !message {
		name, args, _ := strings.Cut(strings.TrimPrefix(sent, "/"), " ")
		name = strings.ToLower(strings.TrimSpace(name))
		args = strings.TrimSpace(args)
		if name == "attach" {
			return back(tea.Batch(cmd, c.attach(args)))
		}
		return back(tea.Batch(cmd, func() tea.Msg { return CommandMsg{Session: id, Name: name, Args: args} }))
	}
	files := make([]Attachment, 0, len(attached))
	for _, a := range attached {
		files = append(files, Attachment{Path: a.Path, MediaType: a.Media, Data: a.Data})
	}
	if c.carriesImages(text) {
		return back(tea.Batch(cmd, c.sendImages(id, text, files, chips)))
	}
	return back(tea.Batch(cmd, c.sendFiles(id, sent, shown, files)))
}

// Sends the message with the files attached to it, the bytes of those recalled and not read yet read off the UI loop first. A file that
// can't be read is said in a notice, and the message goes without it
func (c *Composer) sendFiles(session, text, shown string, files []Attachment) tea.Cmd {
	return func() tea.Msg {
		taken, notes := loaded(files)
		sent := func() tea.Msg { return SubmitMsg{Session: session, Text: text, Shown: shown, Attachments: taken} }
		if len(notes) == 0 {
			return sent()
		}
		return ComposerMsg{composer: c, apply: func() tea.Cmd { return without(notes, sent) }}
	}
}

// What a message sent without the files the notes name does: a notice saying why each was left out, then the message
func without(notes []string, sent tea.Cmd) tea.Cmd {
	switch len(notes) {
	case 0:
		return sent
	case 1:
		return tea.Batch(wm.Notify(notes[0]+" "+lang.T("The message went without it."), wm.Warn), sent)
	}
	return tea.Batch(wm.Notify(strings.Join(notes, " ")+" "+lang.T("The message went without them."), wm.Warn), sent)
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// Reads an image file off the UI loop into an attachment for the next message
func (c *Composer) attach(path string) tea.Cmd {
	path = strings.TrimSpace(path)
	if path == "" {
		return wm.Notify(lang.T("That is not a file path."), wm.Warn)
	}
	path = fsx.ExpandHome(path)
	media, ok := imageTypes[strings.ToLower(filepath.Ext(filepath.Clean(path)))]
	if !ok {
		return wm.Notify(lang.T("Only PNG, JPEG, GIF and WebP images can be attached."), wm.Warn)
	}
	base, name, session := c.base(), filepath.Base(path), c.SessionID
	c.reading = append(c.reading, name)
	return func() tea.Msg {
		if !filepath.IsAbs(path) {
			// The working folder of the process stands in for a folder the app names none of, read here rather than on the UI loop
			dir := base
			if dir == "" {
				dir, _ = os.Getwd()
			}
			path = filepath.Join(dir, path)
		}
		data, err := os.ReadFile(path)
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			i := slices.Index(c.reading, name)
			if i >= 0 {
				c.reading = slices.Delete(c.reading, i, i+1)
			}
			// The prompt took the draft of another session while the file was read: the file waits for the prompt of its own session
			if i < 0 && err == nil {
				if c.away == nil {
					c.away = map[string][]attachment{}
				}
				c.away[session] = append(c.away[session], attachment{Path: path, Media: media, Data: data})
				return nil
			}
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return wm.Notify(lang.T("There is no file at %s.", path), wm.Error)
			case errors.Is(err, fs.ErrPermission):
				return wm.Notify(lang.T("You are not allowed to read %s.", path), wm.Error)
			case err != nil:
				return wm.Notify(lang.T("The file %s could not be read.", path), wm.Error)
			}
			c.attachments = append(c.attachments, attachment{Path: path, Media: media, Data: data})
			return tea.Batch(c.persist(), wm.Notify(lang.T("Attached %s, %s.", filepath.Base(path), lang.Window().Size(float64(len(data)))),
				wm.Success))
		}}
	}
}

// Attaches the image at the path, as the attach command does
func (c *Composer) Attach(path string) tea.Cmd { return c.attach(path) }

// Directory relative attachment paths resolve against, empty while the app names none, where an attachment resolves against the working
// folder of the process as it is read off the UI loop
func (c *Composer) base() string {
	if c.baseDir != nil {
		return c.baseDir()
	}
	return ""
}

// Send button, one arrow whose look follows the session: dim on an empty prompt, a lit pill once there is something to send, a pulsing steer
// arrow while a reply runs and something is typed, a pulsing stop mark while a reply runs on an empty prompt and a cross while the session is
// out of reach. It always takes three cells so the input never re-wraps as the state changes
func (c *Composer) buttonLabel(empty bool) string {
	t := c.theme
	g := t.Glyphs
	glyph := func(mark, fallback string) string {
		if mark == "" {
			return fallback
		}
		return mark
	}
	send, steer, stop, off := glyph(g.Send, ">"), glyph(g.Steer, "~"), glyph(g.Done, "#"), glyph(g.Fail, "x")
	if t.Plain {
		mark := send
		switch {
		case c.Offline:
			mark = off
		case c.busy && empty:
			mark = stop
		case c.busy:
			mark = steer
		}
		if empty && !c.busy && !c.Offline {
			return lipgloss.NewStyle().Foreground(t.TextDim).Render(" " + mark + " ")
		}
		return lipgloss.NewStyle().Reverse(true).Render(" " + mark + " ")
	}
	pulse := (1 + math.Sin(float64(c.Phase)*0.35)) / 2
	cell := lipgloss.NewStyle().Bold(true)
	switch {
	case c.Offline:
		return cell.Foreground(t.Alarm).Render(" " + off + " ")
	case c.busy && empty:
		return cell.Foreground(theme.Mix(t.TextDim, t.Accent, 0.3+0.7*pulse)).Render(" " + stop + " ")
	case c.busy:
		return cell.Foreground(t.Bg).Background(theme.Mix(t.Steel, t.Accent, 0.45+0.55*pulse)).Render(" " + steer + " ")
	case empty:
		return cell.Foreground(t.Steel).Render(" " + send + " ")
	}
	return cell.Foreground(t.Bg).Background(t.Ice).Render(" " + send + " ")
}

// Send button and the cells it takes, painted again only once what it shows changed, so a frame that moves nothing of it paints nothing
func (c *Composer) sendLabel() (string, int) {
	key := buttonKey{themed: c.themed, offline: c.Offline, busy: c.busy, empty: c.Empty()}
	if c.busy && !c.Offline && !c.theme.Plain {
		key.phase = c.Phase
	}
	if s := &c.pill; !s.ok || s.key != key {
		label := c.buttonLabel(key.empty)
		*s = buttonShot{ok: true, key: key, label: label, width: ansi.StringWidth(label)}
	}
	return c.pill.label, c.pill.width
}

// placeholder returns the empty prompt line: the mark alone.
func (c *Composer) placeholder(w int) string {
	t := c.theme
	prompt := t.TextDim
	if c.focused {
		prompt = t.Accent
	}
	return render.Fit(lipgloss.NewStyle().Foreground(prompt).Render(c.ta.Prompt), w, t)
}

// noted reports whether a state of the prompt has its line above the prompt: a hint a screen set, or messages put aside.
// The row stays while the state lasts, so nothing moves when the line's words come and go.
func (c *Composer) noted() bool { return c.Hint != "" || c.stash.Len() > 0 }

// noteText returns the words of the line above the prompt.
func (c *Composer) noteText() string {
	if c.Hint != "" {
		return c.Hint
	}
	return c.stashHint()
}

// noteRows returns the line above the prompt at the width, wrapped whole at space.Lead, laid out again only once its words, the width or the
// theme changed. It is empty while no state has a line there, and one row before the composer was ever fitted to a width.
func (c *Composer) noteRows(w int) []string {
	if !c.noted() {
		return nil
	}
	text := c.noteText()
	if n := &c.note; n.ok && n.text == text && n.w == w && n.themed == c.themed {
		return n.rows
	}
	lead := strings.Repeat(" ", space.Lead)
	parts := []string{text}
	if w > 0 {
		parts = strings.Split(render.Wrap(text, max(w-space.Lead, 1)), "\n")
	}
	rows := make([]string, len(parts))
	for i, part := range parts {
		rows[i] = lead + render.Dim(part, c.theme)
	}
	c.note = noteShot{ok: true, text: text, w: w, themed: c.themed, rows: rows}
	return rows
}

// Fits the input beside the send button at width w, wrapping the text there so the height reads true
func (c *Composer) Fit(w int) int {
	_, bw := c.sendLabel()
	return c.fit(w, bw)
}

// Fits the input beside a send button bw cells wide at width w, the text wrapped again only once what it was fitted for changed
func (c *Composer) fit(w, bw int) int {
	c.width = w
	iw := w
	c.button = sendButton{}
	if w-bw-1 >= 12 {
		iw = w - bw - 1
		c.button = sendButton{x: iw + 1, w: bw}
	}
	key := inputFit{ok: true, iw: iw, themed: c.themed, focused: c.ta.Focused(), minRows: c.minRows, line: c.ta.Line(), col: c.ta.Column()}
	if key != c.fitted {
		c.ta.SetWidth(iw)
		c.fitted = key
	}
	return iw
}

// What the rows of the input are drawn for now
func (c *Composer) inputKey(w, h, iw int) inputKey {
	key := inputKey{w: w, h: h, iw: iw, value: c.ta.Value(), line: c.ta.Line(), col: c.ta.Column(), scroll: c.ta.ScrollYOffset(),
		height: c.ta.Height(), focused: c.ta.Focused(), hint: c.Hint, themed: c.themed}
	key.from, key.to, key.selected = c.ta.Selection()
	if s := c.search; s != nil {
		key.search, key.label, key.query, key.caret = true, c.searchLabel(), s.query.Value(), s.query.Cursor()
	}
	return key
}

// The input beside the send button. The rows of the input are drawn again only once its text, caret, scroll, selection, focus, search,
// size or theme changed, so a frame that only pulses the send button paints the button alone
func (c *Composer) View(w, h int) string {
	rows := max(h, 1)
	button, bw := c.sendLabel()
	iw := c.fit(w, bw)
	// A state's hint takes its own rows above the input, and the input keeps at least one row
	notes := c.noteRows(w)
	top := min(len(notes), rows-1)
	c.button.y, c.shown = top, rows-top
	key := c.inputKey(w, h-top, iw)
	if !c.drawn.ok || c.drawn.key != key {
		c.drawn = inputShot{ok: true, key: key, rows: c.input(rows-top, iw)}
		c.drawn.cut = c.cut
		// The cursor follows from what the rows were drawn for, so it is placed once with them and handed out again while they stand
		c.drawn.cursor = c.ta.Cursor()
	}
	c.cut = c.drawn.cut
	input := c.drawn.rows
	parts := make([]string, 0, max(h, len(input)+top))
	parts = append(parts, notes[:top]...)
	parts = append(parts, input...)
	if c.button.w > 0 && len(parts) > top {
		parts[top] += " " + button
	}
	for len(parts) < h {
		parts = append(parts, "")
	}
	return strings.Join(parts[:h], "\n")
}

// Rows of the input fitted to iw, rows tall at most, the rows scrolled off above kept for the cursor
func (c *Composer) input(rows, iw int) []string {
	input := strings.Split(c.ta.View(), "\n")
	c.cut = 0
	if len(input) > rows {
		cy := 0
		if cur := c.ta.Cursor(); cur != nil {
			cy = cur.Y
		}
		c.cut = min(max(cy-rows+1, 0), len(input)-rows)
		input = input[c.cut : c.cut+rows]
	}
	if c.ta.LineCount() == 1 && c.ta.LineInfo().Height <= 1 {
		for i := 1; i < len(input); i++ {
			input[i] = ""
		}
	}
	if c.ta.Value() == "" && len(input) > 0 {
		input[0] = c.placeholder(iw)
	}
	if c.search != nil && len(input) > 0 {
		input = append([]string{c.searchLine(iw)}, input...)[:len(input)]
	}
	for i := range input {
		input[i] = render.Fit(input[i], iw, c.theme)
	}
	return input
}

// Sends when the click lands on the send button, or stops the running reply when nothing is typed, reporting whether it took the click
func (c *Composer) Click(x, y int) (tea.Cmd, bool) {
	b := c.button
	if b.w == 0 || y != b.y || x < b.x || x >= b.x+b.w {
		return nil, false
	}
	if c.busy && c.Empty() && c.OnStop != nil {
		return c.OnStop(), true
	}
	return c.submit(), true
}

// Completion rows the owner paints over the rows right above the composer, only those for the text typed now, nil when closed or unfocused
func (c *Composer) Popup(w int) []string {
	// The panel of the prompts put aside stands where the popup does while it is open
	if c.stash.Opened() && c.focused {
		return c.stashRows(w)
	}
	comp := c.live()
	if comp == nil || !c.focused || len(comp.items) == 0 {
		return nil
	}
	// The popup is drawn again only for other candidates, another highlight, width or theme
	if p := &c.popped; p.ok && p.comp == comp && p.idx == comp.idx && p.w == w && p.themed == c.themed {
		return slices.Clone(p.rows)
	}
	rows := c.popup(comp, w)
	c.popped = popupShot{ok: true, comp: comp, idx: comp.idx, w: w, themed: c.themed, rows: rows}
	return slices.Clone(rows)
}

// Completion rows of the candidates at the width
func (c *Composer) popup(comp *completion, w int) []string {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	dim := lipgloss.NewStyle().Foreground(t.TextDim).Background(t.Surface)
	lit := lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	// The names take the width of the longest of them all, so their column stays where it is as the rows scroll. A description is whole or
	// gone: when one of them does not fit beside its name, every row leaves its own out and the one of the highlighted row is said under
	// the rows
	names, whole := 0, true
	for _, item := range comp.items {
		names = max(names, ansi.StringWidth(ansi.Strip(item)))
	}
	said := func(i int) string {
		if i < len(comp.descs) {
			return ansi.Strip(comp.descs[i])
		}
		return ""
	}
	for i := range comp.items {
		if desc := said(i); desc != "" && space.Lead+names+2+ansi.StringWidth(desc) > w {
			whole = false
		}
	}
	lead := strings.Repeat(" ", space.Lead)
	// Lines of the popup: the candidates, with a heading over each run of one group once there is more than one group
	type line struct {
		item int
		head string
	}
	headed := slices.ContainsFunc(comp.groups, func(group string) bool { return group != comp.groups[0] })
	var lines []line
	at := 0
	for i := range comp.items {
		if headed && (i == 0 || comp.groups[i] != comp.groups[i-1]) {
			lines = append(lines, line{item: -1, head: comp.groups[i]})
		}
		if i == comp.idx {
			at = len(lines)
		}
		lines = append(lines, line{item: i})
	}
	// The window keeps the highlighted row in view, and the heading over it while it leads its group
	from := 0
	if at >= popupRows {
		from = at - popupRows + 1
	}
	if at > 0 && lines[at-1].head != "" && at-1 < from {
		from = at - 1
	}
	var rows []string
	for _, l := range lines[from:min(from+popupRows, len(lines))] {
		if l.item < 0 {
			rows = append(rows, dim.Bold(true).Render(render.Fit(lead+lang.Upper(l.head), w, t)))
			continue
		}
		name, desc := lead+ansi.Strip(comp.items[l.item]), ""
		if text := said(l.item); text != "" && whole {
			name, desc = lead+render.Fit(ansi.Strip(comp.items[l.item]), names, t)+"  ", text
		}
		row := render.Fit(name+desc, w, t)
		if l.item == comp.idx && !comp.info {
			rows = append(rows, lit.Render(row))
			continue
		}
		cut := min(ansi.StringWidth(name), ansi.StringWidth(row))
		rows = append(rows, base.Render(ansi.Truncate(row, cut, ""))+dim.Render(ansi.TruncateLeft(row, cut, "")))
	}
	if whole {
		return rows
	}
	// As many lines as the longest description wraps to, so the popup keeps its height as the highlight moves
	wrapped := func(text string) []string { return strings.Split(render.Wrap(text, max(w-space.Lead, 1)), "\n") }
	under := 0
	for i := range comp.items {
		if desc := said(i); desc != "" {
			under = max(under, len(wrapped(desc)))
		}
	}
	var now []string
	if desc := said(comp.idx); desc != "" && !comp.info {
		now = wrapped(desc)
	}
	for i := range under {
		text := ""
		if i < len(now) {
			text = now[i]
		}
		rows = append(rows, dim.Render(render.Fit(lead+text, w, t)))
	}
	return rows
}

// Paints the completion popup over the last rows of the lines above the composer, leaving the layout where it was
func OverlayPopup(above []string, popup []string) []string {
	if len(popup) == 0 || len(above) == 0 {
		return above
	}
	popup = popup[max(len(popup)-len(above), 0):]
	copy(above[len(above)-len(popup):], popup)
	return above
}

// Cursor inside the input area, on the search line while a search runs
func (c *Composer) Cursor() *tea.Cursor {
	if !c.focused {
		return nil
	}
	// The input starts below the state's line, which button.y counts
	if c.search != nil {
		_, caret := c.search.query.Line(max(c.width-c.searchLabelWidth(), 1))
		return tea.NewCursor(c.searchLabelWidth()+caret, c.button.y)
	}
	var cur *tea.Cursor
	if s := &c.drawn; s.ok && c.inputKey(s.key.w, s.key.h, s.key.iw) == s.key {
		if s.cursor == nil {
			return nil
		}
		held := *s.cursor
		cur = &held
	} else if cur = c.ta.Cursor(); cur == nil {
		return nil
	}
	cur.Y += c.button.y - c.cut
	return cur
}

// Short trailer naming the attachments with their size and the history position
func (c *Composer) Status() string {
	var parts []string
	said := lang.Window()
	// Files recalled with a prompt count as being read until their bytes are in
	n, size, unread := 0, 0, 0
	for _, a := range c.attachments {
		if a.Data == nil {
			unread++
			continue
		}
		n, size = n+1, size+len(a.Data)
	}
	if n > 0 {
		parts = append(parts, lang.N(n, "%[1]s image attached, %[2]s", "%[1]s images attached, %[2]s", said.Number(n), said.Size(float64(size))))
	}
	// Images a label of the prompt attaches as it is sent, by name
	if names := c.labelled(); len(names) > 0 {
		parts = append(parts, lang.N(len(names), "%s attached", "%s attached", said.ListMore(3, names...)))
	}
	if folded := c.foldStatus(); folded != "" {
		parts = append(parts, folded)
	}
	if n := len(c.reading) + unread; n > 0 {
		parts = append(parts, lang.N(n, "reading %s image...", "reading %s images...", said.Number(n)))
	}
	if n := c.stash.Len(); n > 0 {
		parts = append(parts, lang.N(n, "%s stashed message", "%s stashed messages", said.Number(n)))
	}
	if c.recalling() {
		parts = append(parts, lang.T("history %d/%d", c.cursor+1, len(c.ring)))
	}
	return strings.Join(parts, " "+c.theme.Glyphs.Sep+" ")
}

// Reports whether a backslash sits right before the cursor
func (c *Composer) escaped() bool {
	lines := strings.Split(c.ta.Value(), "\n")
	row := min(c.ta.Line(), len(lines)-1)
	runes := []rune(lines[row])
	col := min(c.ta.Column(), len(runes))
	return col > 0 && runes[col-1] == '\\'
}

// Reverse search through the history, readline style, with the prompt it started from kept to put back on cancel
type historySearch struct {
	query *field.Field
	// Ring index of the match in view, len(ring) while nothing matches
	at          int
	saved       string
	savedCursor int
	// Whether only the prompts of the bound session are searched
	mine bool
	// Text of each ring entry in lower case, folded the first time the search looks at it, and whether it was, so a key typed into the
	// query or a frame drawn while it runs folds no entry again
	folded []string
	known  []bool
}

// Text of ring entry i in lower case, folded once for the search
func (s *historySearch) fold(i int, text string) string {
	if i >= len(s.known) {
		return strings.ToLower(text)
	}
	if !s.known[i] {
		s.folded[i], s.known[i] = strings.ToLower(text), true
	}
	return s.folded[i]
}

// Starts a reverse search from the prompt as it stands, over every session's prompts
func (c *Composer) startSearch() {
	if c.ring == nil {
		if c.History == nil {
			return
		}
		c.draft = c.ta.Value()
		c.ring = c.History.Entries()
		c.cursor = len(c.ring)
	}
	c.keepSlot()
	snap := c.snap()
	c.search = &historySearch{query: field.New(""), at: len(c.ring), saved: snap.value, savedCursor: snap.cursor, folded: make([]string, len(c.ring)),
		known: make([]bool, len(c.ring))}
	c.comp = nil
}

// Whether a reverse search runs
func (c *Composer) Searching() bool { return c.search != nil }

// Whether ring entry i matches the search, its text holding the query and its session the bound one while the search keeps to it
func (c *Composer) matches(i int) bool {
	s := c.search
	if i < 0 || i >= len(c.ring) {
		return false
	}
	e := c.ring[i]
	if s.mine && e.Session != c.SessionID {
		return false
	}
	return strings.Contains(s.fold(i, e.Text), strings.ToLower(s.query.Value()))
}

// Puts the newest match at or before index i in view, keeping the one in view when nothing older matches
func (c *Composer) searchFrom(i int) {
	for ; i >= 0; i-- {
		if c.matches(i) {
			c.search.at = i
			c.revision++
			c.ta.SetValue(c.slotText(i))
			c.ta.MoveToEnd()
			return
		}
	}
}

// Takes typed or pasted text into the query, the search narrowing from the match in view and otherwise from the newest entry
func (c *Composer) searchTyped(msg tea.Msg) {
	if !c.search.query.Take(msg) {
		return
	}
	c.searchFrom(min(c.search.at, len(c.ring)-1))
	if !c.matches(c.search.at) {
		c.searchFrom(len(c.ring) - 1)
	}
}

// Takes an action while a search runs: the search key steps older, the completion key narrows it to the bound session or widens it again,
// editing keys change the query, escape puts the prompt back, enter and any other key keep the match for editing. Reports whether the
// action was used up and the command it needs
func (c *Composer) SearchKey(id string) (tea.Cmd, bool) {
	s := c.search
	if s == nil {
		return nil, false
	}
	switch {
	case id == "composer.history.search":
		c.searchFrom(s.at - 1)
	case id == "complete.start":
		s.mine = !s.mine
		c.searchFrom(len(c.ring) - 1)
	case strings.HasPrefix(id, "text."):
		before := s.query.Value()
		cmd, used := s.query.Action(id)
		if s.query.Value() != before {
			c.searchFrom(len(c.ring) - 1)
		}
		if used {
			return cmd, true
		}
		return c.keepMatch(), false
	case id == "session.stop":
		c.search = nil
		c.forget()
		c.revision++
		c.restore(composerSnap{value: s.saved, cursor: s.savedCursor})
		c.comp, c.quiet = nil, s.saved
	default:
		return c.keepMatch(), id == "composer.send"
	}
	return nil, true
}

// Ends the search with the match in view as the slot being edited, with the files it was sent with, the draft past the newest entry when
// nothing matched. The command reads the files of the match again
func (c *Composer) keepMatch() tea.Cmd {
	s := c.search
	c.search = nil
	c.comp, c.quiet = nil, c.ta.Value()
	if s.at < len(c.ring) {
		c.cursor = s.at
		return c.recalled(c.ring[s.at])
	}
	return nil
}

// searchHead returns what leads the search line: the search mark in the mark column, then at space.Lead the label and a blank before the
// query.
func (c *Composer) searchHead() string {
	glyph := c.theme.Glyphs.Search
	accent := lipgloss.NewStyle().Foreground(c.theme.Accent)
	return accent.Render(glyph) + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(glyph), 1)) + accent.Render(c.searchLabel()+" ")
}

// Columns the head of the search line takes before the query
func (c *Composer) searchLabelWidth() int {
	return ansi.StringWidth(c.searchHead())
}

// Label of the search line, its scope and whether the entry in view matches the query
func (c *Composer) searchLabel() string {
	s := c.search
	switch {
	case s.query.Value() != "" && !c.matches(s.at):
		return lang.T("No match:")
	case s.mine:
		return lang.T("Search this session:")
	}
	return lang.T("Search history:")
}

// Line the composer shows while a search runs, the head and the query
func (c *Composer) searchLine(w int) string {
	query, _ := c.search.query.Line(max(w-c.searchLabelWidth(), 1))
	return render.Fit(c.searchHead()+query, w, c.theme)
}
