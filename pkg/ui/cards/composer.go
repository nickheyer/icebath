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

// maxInputRows is the row count at which the input stops growing and starts to scroll
const maxInputRows = 6

// minInputRows is the row count that the input keeps even when its text needs fewer rows
const minInputRows = 2

// Rows the completion popup shows at most
const popupRows = 8

// popupLeast is the narrowest popup: one column of text and the blank after it inside the popup's surface.
const popupLeast = 1 + litEdge

// minInputWidth is the narrowest the input gets beside the send button. A composer without room for that width and the button leaves the
// button out.
const minInputWidth = 12

// buttonGap is the number of blank columns between the input and the send button, the gap between two cells on a row. The button's own
// blank at each side of its arrow is inside its filled box, so this gap belongs to neither.
const buttonGap = render.ColumnGap

// paneLine returns the columns from the mark column to the last text column in a pane w columns wide: the pane less the scrollbar's rail,
// which stays clear whether or not the input or the popup shows a bar there, so nothing moves when a bar comes and goes.
func paneLine(w int) int { return max(w-space.Rail, 1) }

// One file attached to the next message
type attachment struct {
	Path  string
	Media string
	Data  []byte
}

// completion has the candidates that the app offers for one prompt text, the highlighted candidate, and the offset where the candidates
// replace the text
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
	// info is true when every row only informs, such as a row that says completion is unavailable. Keys then pass through to the prompt
	info bool
}

// Offer is a candidate from an app completion source. Its text goes in from the replace offset, and an offer without text only informs
type Offer struct {
	Text    string
	Display string
	Meta    string
	// Group is the heading for the candidate in the list. Candidates with the same heading come together, and headings show only once the
	// list has more than one heading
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

// Entry is a prompt that was sent or left as a draft, with the chips for its labels, the session where the user typed it, the folder, and
// the time
type Entry struct {
	Text    string `json:"text"`
	Chips   []Chip `json:"chips,omitempty"`
	Session string `json:"sid,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	At      int64  `json:"ts,omitempty"`
}

// History stores the prompts that every composer recalls. All composers share one store and read it at each recall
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

// undoLimit is the maximum number of edits that the undo trail keeps
const undoLimit = 200

// Most bytes of prompt text the undo trail keeps over all its edits, so a long prompt edited many times holds a few copies of itself at most
const undoBytes = 4 << 20

// composerSnap is the prompt state that an undo or redo restores: the text and the cursor as a rune offset
type composerSnap struct {
	value  string
	cursor int
}

// Composer is a multi-line prompt with a history ring over the shared store, the app's completion candidates, attachments and a draft for
// each session.
type Composer struct {
	ta      textarea.Model
	focused bool
	// ring has the store entries from the moment recall left the draft. The cursor walks this ring until the next send or the return to the
	// draft
	ring   []Entry
	cursor int
	draft  string
	// edits has the text typed into recalled entries, kept while the cursor moves through the ring and dropped at the next send
	edits map[int]string
	// draftFiles has the files attached to the draft, set apart while the prompt shows a recalled entry that has its own files
	draftFiles []attachment
	// away maps each session to the files read for its prompt after the prompt took the draft for another session. The files are attached
	// when that session comes back
	away map[string][]attachment
	// Reverse search through the history while it runs
	search      *historySearch
	comp        *completion
	quiet       string
	attachments []attachment
	dir         string
	draftPath   string
	drafts      drafts
	// last and lastFiles are the draft text and the attached file paths from the last write to the draft file
	last      string
	lastFiles []string
	baseDir   func() string
	theme     theme.Theme
	keys      *keys.Map
	busy      bool
	button    sendButton
	// cut is the first of the text's rows that the input showed in the last view, the rows above it scrolled out of view. scroll is the
	// first row to show, which the wheel and the input's scrollbar move, and which follows the caret whenever the text or the caret moved
	// (revealed has what it last followed). inBar is the input's scrollbar as last drawn, inGrip its pointer state, and inSide the input's
	// rows laid beside it.
	cut      int
	scroll   int
	revealed revealKey
	inBar    Scrollbar
	inGrip   Grip
	inSide   render.Scrolled
	// selecting is true from a press on the input's text until its release, while the drag selects text
	selecting bool
	// popGrip is the pointer state on the scrollbar beside the popup's lines, and popTop is the completion popup's first visible line,
	// which follows the highlighted candidate whenever the candidates or the highlight moved (popSeen has what it last followed).
	popGrip Grip
	popTop  int
	popSeen popSeen
	// shown is the number of rows the input took in the last view, and top the row it started at, under the hint line and its gap.
	shown, top int
	// width is the composer's last fitted width, and inputW the input's columns from the mark column at that width. bare is true while the
	// input is too narrow for its prompt mark and goes without it.
	width, inputW int
	bare          bool
	// popItems has the item that each popup row showed when Popup last returned: a candidate, or a stashed prompt, -1 for a heading or a
	// description row, so a click on a row picks the row's item. popBar is the scrollbar beside the popup's lines at that time
	popItems   []int
	popBar     panelBar
	undo, redo []composerSnap
	// Number that changes whenever the draft is replaced as a whole rather than edited in place
	revision int
	// minRows is the row count that the prompt keeps even when its text needs fewer rows
	minRows   int
	SessionID string
	// History is the store for the prompts that the history ring recalls. When History is nil, the composer does not keep a history
	History History
	// Volatile reports whether typed text must stay off disk. The composer then keeps the draft and history only in memory
	Volatile func() bool
	// Literal passes every sent line to the app verbatim, including commands
	Literal bool
	// Drops makes the composer treat a paste of file paths dropped on the terminal as attachments (drop.go): an image becomes a message
	// image, and another file or a folder becomes the mention text that Mention writes. When Mention is nil or writes nothing, the path
	// stays unchanged
	Drops   bool
	Mention func(path string, folder bool) string
	// Pasted is the folder that keeps the images pasted from the clipboard or as data, and the pages rendered from PDFs, for the labels that
	// refer to them (clipboard.go). When Pasted is empty, the folder is the system temporary folder
	Pasted string
	// warned reports whether the composer already showed the full notice about the program that the clipboard image needs, or about why no
	// desktop clipboard is reachable. Later notices are short
	warned bool
	// Pages handles a PDF dropped on the terminal, like /image with named pages: the app inserts its pages at the cursor, as images, or as
	// text for a model without image input. When Pages is nil, a PDF stays a file mention that Mention writes (pdf.go)
	Pages func(path, pages string) tea.Cmd
	// Hint is the text that an empty prompt shows in place of the command and palette legend
	Hint string
	// Puts the highlighted offer in from its replace offset when the popup is accepted
	Apply func(text string, replace int) tea.Cmd
	// Called before the prompt is read for sending, for an app that rewrites its draft first
	Sending func()
	// Stops the running reply, what the send button does while a reply runs and nothing is typed
	OnStop func() tea.Cmd
	// Offline reports whether the session is out of reach. The send button then shows that it cannot send
	Offline bool
	// Steps the send button has pulsed through while a reply runs, moved on by Animate
	Phase int
	// Seconds the send button has pulsed for since the reply began
	pulse float64
	// themed is the current theme revision, drawn has the input rows from the last drawing, and popped has the completion popup from the last
	// drawing
	themed uint64
	drawn  inputShot
	popped popupShot
	// fitted records the state from the last input fit, and pill has the send button from the last paint
	fitted inputFit
	pill   buttonShot
	// Names of the images being read off the UI loop to attach, said in the status until they are read
	reading []string
	// stash has the stashed prompts (stash.go). stashPath is the stash file for the bound session, and an empty path keeps the stash in memory.
	// stashRead counts stash file reads, so the composer drops a read that a later binding overtook
	stash     Stash
	stashPath string
	stashRead int
	// stashed is the stash panel's last drawing (stash.go), stashTop is its first visible draft line, and stashSeen is the stash revision
	// and highlight that the visible lines last followed, so the highlighted draft scrolls into sight after it moved
	stashed   stashShot
	stashTop  int
	stashSeen [2]int
	// Settings returns the kit setting values by name. The prompt reads from them whether the stash returns a prompt after a send and how
	// the prompt folds long pastes. When Settings is nil, the defaults apply
	Settings func() map[string]string
	// folded has the pastes folded into chips (fold.go), newest last, each with its own label. unfolded is the paste unfolded into the
	// prompt to read and edit, or nil when no paste is unfolded, and unfoldedAt is the prompt text from when that span was last placed on it
	folded     []Chip
	unfolded   *foldSpan
	unfoldedAt string
	// When the user last changed the prompt, zero before they did
	typedAt time.Time
	// note caches the hint rows above the prompt.
	note noteShot
	// vi is the state of the vi keys (vi.go), and bound is the keymap's version when the prompt last bound its keys, so a changed key or the
	// vi switch takes hold without a message
	vi    vi
	bound uint64
}

// revealKey has the input's state when its rows last followed the caret: the text, the caret and the visible rows. A change in any of
// them brings the caret's row into sight again.
type revealKey struct {
	value     string
	line, col int
	rows      int
}

// popSeen is what the completion popup's lines last followed the highlight for: the candidates and the highlighted candidate.
type popSeen struct {
	comp *completion
	idx  int
}

// noteShot has the rows for the hint line above the prompt from the last layout, with the words, width and theme that layout used
type noteShot struct {
	ok     bool
	text   string
	w      int
	themed uint64
	rows   []string
}

// TypedAt returns when the user last edited the prompt, or zero before the first edit. Whoever rings the terminal bell holds the bell while
// the user types in the window
func (c *Composer) TypedAt() time.Time { return c.typedAt }

// inputFit records the input's last fit: the width beside the send button, the theme for its prompt mark, its focus, its least rows, the
// cursor place, which fitting scrolls into view, and whether the input goes without its mark. The input wraps its text again on its own
// with every text change except a deleted selection, which fits it again, so a frame that changed none of these leaves the wrapping
// unchanged.
type inputFit struct {
	ok        bool
	iw        int
	themed    uint64
	focused   bool
	minRows   int
	line, col int
	bare      bool
}

// buttonKey has the inputs for the send button paint: the theme, whether the session is out of reach, whether a reply runs, whether the
// prompt is empty, and the pulse step, zero while the button does not pulse
type buttonKey struct {
	themed               uint64
	offline, busy, empty bool
	phase                int
}

// buttonShot is the send button from the last paint, with its cells and the key for that paint
type buttonShot struct {
	ok    bool
	key   buttonKey
	label string
	width int
}

// pulseRate is the number of send button pulse steps each second
const pulseRate = 12

// inputKey has the inputs for the input row drawing: the size, the text with the caret, the input scroll and selection, whether the input
// has the focus, the empty prompt hint, the search line and the theme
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

// inputShot is the input's rows as last drawn, fitted to the width beside the send button, with the text's row count, the rows scrolled
// off above them, and the input's cursor at that drawing. The cursor is nil when the input has no cursor.
type inputShot struct {
	ok     bool
	key    inputKey
	rows   []string
	total  int
	cut    int
	cursor *tea.Cursor
}

// popupShot is the completion popup's last drawing, with its inputs: the offered candidates, the highlighted candidate, the size, the
// theme, the first visible line and the pointer on its scrollbar, and the candidate on each row.
type popupShot struct {
	ok     bool
	comp   *completion
	idx    int
	w, h   int
	themed uint64
	top    int
	grip   Grip
	rows   []string
	items  []int
	bar    panelBar
}

// DraftPath returns the draft file for a session under dir
func DraftPath(dir, sessionID string) string {
	return filepath.Join(dir, "drafts", sessionID+".json")
}

// NewComposer builds a composer on the keymap. It keeps the drafts for the sessions it binds under dir, and does not keep drafts when dir is
// empty. It completes paths against base
func NewComposer(t theme.Theme, km *keys.Map, dir string, base func() string) *Composer {
	ta := textarea.New()
	ta.Prompt = promptMark(t)
	ta.Placeholder = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.DynamicHeight = true
	ta.MinHeight = minInputRows
	// The text area grows to all its rows, and the composer shows up to maxInputRows rows, which scroll beside the input's scrollbar and
	// follow the caret, so every line can be reached
	ta.MaxHeight = 0
	ta.SetHeight(minInputRows)
	ta.SetVirtualCursor(false)
	c := &Composer{ta: ta, baseDir: base, keys: km, dir: dir, minRows: minInputRows}
	c.Rebind()
	c.SetTheme(t)
	c.last = c.ta.Value()
	return c
}

// SetDraftDir sets the folder for the bound session drafts. An empty dir keeps the drafts in memory
func (c *Composer) SetDraftDir(dir string) { c.dir = dir }

// Bind binds the prompt to a session. Text typed before any session was bound moves to it. A prompt bound to another session keeps its
// draft there and takes the draft for the new session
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
	// The files attached to the prompt stay with the draft for the session where they were attached, and that draft keeps them. Files read
	// for this session prompt after the prompt left this session come back to it
	c.attachments, c.reading = nil, nil
	c.last, c.lastFiles = "", nil
	parked := c.away[sessionID]
	delete(c.away, sessionID)
	return c.loadDraft(parked)
}

// ComposerMsg is a result that a composer read off the UI loop, such as the draft for the session it bound or an image to attach. The card
// that has the composer passes this message back to its Update, so the composer applies it on the UI loop
type ComposerMsg struct {
	composer *Composer
	apply    func() tea.Cmd
}

// loadDraft reads the bound session draft off the UI loop. When the read ends, the draft text and attached files go into the prompt,
// unless the user typed into the prompt, gave it a file or bound it elsewhere meanwhile. Then the files read for this session prompt after
// it left are attached to it, or wait for it again when it left once more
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

// Rebind rebuilds the input editing bindings from the keymap, and turns vi keys on or off as the keymap says. Turning them off returns the
// prompt to insert mode and drops what was half typed. Every other key only types text
func (c *Composer) Rebind() {
	c.ta.KeyMap = editingKeys(c.keys)
	c.bound = c.keys.Version()
	c.viSwitch(c.keys.Vi())
}

// rebound rebinds the prompt once the keymap changed since it last bound its keys
func (c *Composer) rebound() {
	if c.keys.Version() != c.bound {
		c.Rebind()
	}
}

// editingKeys returns the text editing bindings for the multi line input from the text context in the shared keymap that every field uses,
// and the prompt row moves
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

// SetTheme paints the input with the theme.
func (c *Composer) SetTheme(t theme.Theme) {
	c.ta.SetStyles(editorStyles(t))
	c.theme = t
	c.themed++
	c.prompted()
}

// prompted sets the prompt mark on the input's first row and as many blanks on every row after it, so a long prompt never reads as several.
// An input too narrow for the mark and one column of text past space.Lead goes without the mark, so its text keeps every column.
func (c *Composer) prompted() {
	mark := promptMark(c.theme)
	if c.bare {
		mark = ""
	}
	c.ta.Prompt = mark
	width := ansi.StringWidth(mark)
	c.ta.SetPromptFunc(width, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return mark
		}
		return strings.Repeat(" ", width)
	})
}

// editorStyles returns the multi line input styles for the theme and leaves the cursor line plain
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
	st.Cursor.Color = nil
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

// SetValueAt replaces the text with the cursor at a rune offset in the text, and otherwise works like SetValue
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

// Cut removes the span when it is still the selected span, like a cut once the clipboard has its text
func (c *Composer) Cut(span Selection) tea.Cmd {
	now, ok := c.Selection()
	if !ok || now != span {
		return nil
	}
	before := c.snap()
	c.ta.DeleteSelection()
	// Deleting a selection is the only text change that the input does not wrap again on its own, so the composer fits the input again
	c.fitted.ok = false
	c.tracked(before)
	return c.persist()
}

// Holds reports whether a composer cell showed the input or its scrollbar in the composer's last view. A press on the input places the
// cursor and a drag selects text, and a press on the scrollbar pages the input's rows or grabs the thumb, which the drag moves. The input
// spans its rows from the mark column to the column before the send button's gap.
func (c *Composer) Holds(x, y int) bool {
	return c.search == nil && (x >= 0 && x < c.inputW && y >= c.top && y < c.top+c.shown || c.onInputBar(x, y))
}

// onInputBar reports whether a composer cell lies on the input's scrollbar rail while the input's rows scroll.
func (c *Composer) onInputBar(x, y int) bool {
	return c.width >= render.ScrollbarWidth && c.inBar.Scrolls() && x >= c.width-space.Rail && x < c.width && y >= c.top && y < c.top+c.shown
}

// Hover lights the part of the input's scrollbar under the pointer at a composer cell, and reports whether the lit part changed. A cell
// of -1, -1 means the pointer left the composer.
func (c *Composer) Hover(x, y int) bool {
	return c.inGrip.Hover(c.inputBar(), y-c.top, x >= 0 && c.search == nil && c.onInputBar(x, y))
}

// inputBar returns the input's scrollbar as last drawn, at the input's scroll now and lit where the pointer is on it.
func (c *Composer) inputBar() Scrollbar {
	b := c.inGrip.On(c.inBar)
	b.Offset = min(max(c.scroll, 0), max(b.Total-b.Visible, 0))
	return b
}

// Wheel scrolls the input's rows by step, down for a positive step, for a wheel turn at a composer cell over the input or its scrollbar
// while the input has more rows of text than it shows, and reports whether it took the turn. The caret stays where it is.
func (c *Composer) Wheel(x, y, step int) bool {
	if !c.inBar.Scrolls() || !c.Holds(x, y) {
		return false
	}
	c.scrollInput(c.scroll + step)
	return true
}

// cell returns the text area cell where the grapheme drawn on a composer cell starts. The text area places a cell rune by rune, which lands
// inside an emoji joined from several runes or between a letter and its marks, so the row is walked grapheme by grapheme.
func (c *Composer) cell(x, y int) (int, int) {
	y += c.cut - c.top
	gutter := ansi.StringWidth(c.ta.Prompt)
	first, last := c.ta.PositionAt(gutter, y), c.ta.PositionAt(c.inputW, y)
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

// Press starts a selection at a composer cell and puts the cursor on the grapheme drawn there. A press on the input's scrollbar pages its
// rows from a cap, and from the track grabs the thumb, which the drag then moves.
func (c *Composer) Press(x, y int) {
	if c.onInputBar(x, y) {
		switch hit, top := c.inGrip.Press(c.inputBar(), y-c.top); hit {
		case ScrollPageUp:
			c.scrollInput(c.scroll - max(c.shown-1, 1))
		case ScrollPageDown:
			c.scrollInput(c.scroll + max(c.shown-1, 1))
		case ScrollJump:
			c.scrollInput(top)
		}
		return
	}
	c.selecting = true
	x, y = c.cell(x, y)
	c.ta.BeginSelection(x, y)
}

// Drag moves the input's scrollbar thumb that a press grabbed to a composer cell, wherever the cell is, and otherwise extends the selection
// that a press started to that cell.
func (c *Composer) Drag(x, y int) {
	if top, held := c.inGrip.Drag(c.inputBar(), y-c.top, true); held {
		c.scrollInput(top)
		return
	}
	if !c.selecting {
		return
	}
	x, y = c.cell(x, y)
	c.ta.ExtendSelection(x, y)
}

// Release releases a scrollbar thumb that a press grabbed, beside the input or beside the popup, and otherwise ends the selection that a
// press started. A press and release on one place leave the cursor there without a selection. With vi keys on outside insert mode a drag
// selects in visual mode and a click puts the cursor on a character.
func (c *Composer) Release() {
	c.inGrip.Release()
	c.popGrip.Release()
	if c.selecting {
		c.selecting = false
		c.ta.EndSelection()
		c.viPointed()
	}
}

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

// ClearSelection drops the selection and leaves the text unchanged
func (c *Composer) ClearSelection() { c.ta.ClearSelection() }

// BackToDraft leaves a recalled history entry for the unsent draft and the files attached to it, and keeps the text typed into the entry
// for when the entry comes back. The draft is already in memory, so nothing is read for it
func (c *Composer) BackToDraft() {
	if c.recalling() {
		c.recall(len(c.ring) - c.cursor)
	}
}

// Whether the prompt shows a history entry rather than the draft
func (c *Composer) recalling() bool { return c.ring != nil && c.cursor < len(c.ring) }

// Position in the history while recalling, false at the unsent draft
func (c *Composer) Recalling() (int, bool) { return c.cursor, c.recalling() }

// Kept returns the texts that the prompt keeps off screen while it shows another slot: the draft and the edited history entries. The chips
// in these texts must stay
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

// leaveRing forgets the ring and its edits, and the prompt on screen becomes the draft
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

// live returns the candidates offered for exactly the text typed now, or nil while the text moved on and the next answer is pending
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

// Offer shows the candidates that the app found for a prompt text, and an empty offer list closes the popup. The first candidate is
// highlighted, unless the popup already showed this text and its highlighted row is offered again, which keeps the highlight. The composer
// drops an answer for text that no longer matches the prompt. The list on screen follows the typing on its own until the answer for the
// current text replaces it. With vi keys on the popup shows in insert mode only, where the keys type
func (c *Composer) Offer(value string, offers []Offer, replace int) {
	if value != c.ta.Value() {
		return
	}
	if len(offers) == 0 || value == c.quiet || c.vi.on && c.vi.mode != viInsert {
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

// subsequence reports whether every rune in word appears in text in order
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

// SetMinRows sets the row count that the prompt keeps even when its text needs fewer rows, such as one row on a small terminal where every
// row counts
func (c *Composer) SetMinRows(n int) {
	n = min(max(n, 1), maxInputRows)
	if c.minRows == n {
		return
	}
	c.minRows = n
	c.ta.MinHeight = n
}

// Height returns the rows the composer wants at the width it was last fitted to: the rows the hint line directly above the input wraps to,
// then the input, two rows at least unless set lower, growing with the wrapped text only up to maxInputRows, past which the input scrolls.
// The completion popup floats over the rows above the composer (see Popup), so opening, narrowing or closing it never moves the layout.
func (c *Composer) Height() int {
	c.rebound()
	return min(max(c.ta.Height(), c.minRows), maxInputRows) + c.above(len(c.noteRows(c.width)))
}

// above returns the rows directly over the input for a hint line that wraps to that many rows, none without a hint.
func (c *Composer) above(notes int) int {
	return notes
}

// Reports whether the input is empty with nothing attached
func (c *Composer) Empty() bool {
	return strings.TrimSpace(c.ta.Value()) == "" && len(c.attachments) == 0
}

// Moves the input focus with the card focus
func (c *Composer) SetFocus(on bool) tea.Cmd {
	c.focused = on
	if on {
		c.ta.Focus()
		return nil
	}
	c.ta.Blur()
	c.comp = nil
	return nil
}

// Takes pasted text and typed keys the keymap left unbound, which insert their text. With vi keys on, a key typed outside insert mode is a
// vi command (vi.go)
func (c *Composer) Update(msg tea.Msg) tea.Cmd {
	c.rebound()
	cmd := c.update(msg)
	c.viHold()
	return cmd
}

// update takes a message for Update
func (c *Composer) update(msg tea.Msg) tea.Cmd {
	// The composer may run owner callbacks while it applies a result read off the UI loop, and those callbacks may change what cards show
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
		if v := &c.vi; v.on && (v.cmd.asking != 0 || v.mode == viReplace) {
			// A paste goes into the search being typed on one line, and in replace mode over the text as if typed
			content := msg.Content
			if v.mode != viReplace {
				content = strings.ReplaceAll(content, "\n", " ")
			}
			var cmds []tea.Cmd
			for _, k := range viKeys(content) {
				cmds = append(cmds, c.viPress(k))
			}
			return tea.Batch(cmds...)
		}
		if c.vi.on && c.vi.mode == viInsert {
			c.vi.note(viKeys(msg.Content)...)
		}
		if c.Drops {
			if cmd, image := c.pastedImage(msg); image {
				return cmd
			}
		}
		if c.Drops && filedrop.Looks(msg.Content) {
			return c.drop(msg)
		}
		// A long paste goes in folded into a chip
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
		// This message is the terminal answer to the search query paste key, which asked the terminal for its clipboard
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
		if c.vi.on && c.vi.mode != viInsert {
			return c.viKey(msg)
		}
		if c.vi.on {
			c.vi.note(viKeys(msg.Text)...)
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

// Send sends the prompt verbatim and ignores the completion popup. A line that ends in a backslash breaks there instead while the keys
// type. With vi keys on it returns the prompt to insert mode
func (c *Composer) Send() tea.Cmd {
	c.comp = nil
	if (!c.vi.on || c.vi.mode == viInsert) && c.escaped() {
		before := c.snap()
		c.breakLine()
		c.tracked(before)
		return c.persist()
	}
	c.viBack()
	return c.submit()
}

// Action carries out a keymap action for the prompt or its completion popup. With vi keys on, vi.escape, vi.redo and the named keys of
// the prompt have their vi meaning (vi.go). The action may run owner callbacks and so change what cards show
func (c *Composer) Action(id string) tea.Cmd {
	Stir()
	c.rebound()
	defer c.viHold()
	if c.search != nil {
		// A search that ends with the action forwards the action and adds the command that keeping its match needs
		cmd, used := c.SearchKey(id)
		if used {
			return cmd
		}
		return tea.Batch(cmd, c.action(id))
	}
	if cmd, used := c.viAction(id); used {
		return cmd
	}
	return c.action(id)
}

// action carries out a keymap action for the prompt or its completion popup while no search runs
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
		return c.paste(1, nil)
	}
	if !strings.HasPrefix(id, "text.") && id != "composer.up" && id != "composer.down" {
		return nil
	}
	// A label, the chip for a paste or for an image, is moved over and deleted as one unit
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

// paste reads the clipboard off the UI loop through the system clipboard program. The clipboard text goes in at the cursor like a paste,
// times times one after the other, and replaces any selection. The read text comes back in a ComposerMsg, which the owner passes back like
// every other ComposerMsg. When the clipboard has no text that the user meant, such as when it has an image, the composer attaches that
// image where the app takes drops. then, when not nil, runs once the paste went in, with the prompt from before it
func (c *Composer) paste(times int, then func(before composerSnap) tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		read := textarea.Paste()
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			before := c.snap()
			var cmds []tea.Cmd
			for range max(times, 1) {
				var cmd tea.Cmd
				c.ta, cmd = c.ta.Update(read)
				cmds = append(cmds, cmd)
			}
			after := func(cmd tea.Cmd) tea.Cmd {
				if then == nil {
					return cmd
				}
				return tea.Batch(cmd, then(before))
			}
			if c.Drops && !c.pastedText(before) {
				c.restore(before)
				return after(c.clipboardImage(false))
			}
			// A long paste goes in folded into a chip, in place of the text that the paste inserted
			start, end := inserted(before.value, c.ta.Value())
			if runes := []rune(c.ta.Value()); c.folds(string(runes[start:end])) {
				c.restore(composerSnap{value: string(runes[:start]) + string(runes[end:]), cursor: start})
				return after(tea.Batch(append(cmds, c.foldAt(string(runes[start:end]), before))...))
			}
			c.tracked(before)
			c.follow()
			return after(tea.Batch(append(cmds, c.persist())...))
		}}
	}
}

// graphemeStops returns the rune offsets where the grapheme clusters in line start, with the line length last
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

// cursorLine returns the cursor line as runes and the cursor column in that line
func (c *Composer) cursorLine() ([]rune, int) {
	lines := strings.Split(c.ta.Value(), "\n")
	line := []rune(lines[min(c.ta.Line(), len(lines)-1)])
	return line, min(c.ta.Column(), len(line))
}

// graphemeSteps returns how many rune steps a key takes in the input to cross the whole grapheme beside the cursor, a letter with its
// combining marks or an emoji joined from several runes, and one step for every key that moves or deletes by something else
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
	c.place(s.cursor)
}

// place puts the cursor at a rune offset in the prompt and leaves the text and any selection as they are
func (c *Composer) place(at int) {
	lines := strings.Split(c.ta.Value(), "\n")
	row, col := 0, at
	for row < len(lines)-1 && col > utf8.RuneCountInString(lines[row]) {
		col -= utf8.RuneCountInString(lines[row]) + 1
		row++
	}
	c.ta.MoveToBegin()
	for c.ta.Line() < row {
		line, column := c.ta.Line(), c.ta.Column()
		c.ta.CursorDown()
		if c.ta.Line() == line && c.ta.Column() == column {
			break
		}
	}
	c.ta.SetCursorColumn(col)
}

// tracked records the prompt from before a changing edit on the undo trail and drops the redo trail. An edited history entry stays on
// screen. With vi keys on, the first edit of an insert or a replace marks where it began, so leaving the mode makes the whole of it one
// step, and an edit typed in insert mode with no command before it begins an insert for the repeat key
func (c *Composer) tracked(before composerSnap) {
	if c.ta.Value() == before.value {
		return
	}
	kept := len(c.undo) + 1
	c.undo = keptSnaps(append(c.undo, before))
	c.redo = nil
	c.typedAt = time.Now()
	if v := &c.vi; v.on {
		v.mark -= kept - len(c.undo)
		if (v.mode == viInsert || v.mode == viReplace) && !v.marked {
			v.mark, v.marked = len(c.undo)-1, true
		}
		v.typed([]rune(before.value), before.cursor)
	}
	// A paste unfolded into the prompt is kept on its text edit by edit
	c.followUnfolded()
}

// keptSnaps trims a trail to its newest edits within the edit and byte limits, and always keeps the newest edit. It clears the dropped
// entries so their text is freed
func keptSnaps(trail []composerSnap) []composerSnap {
	from, size := len(trail)-1, len(trail[len(trail)-1].value)
	for from > 0 && len(trail)-from < undoLimit && size+len(trail[from-1].value) <= undoBytes {
		from--
		size += len(trail[from].value)
	}
	clear(trail[:from])
	return trail[from:]
}

// Drops both trails when the prompt is replaced from outside the typing, and the paste unfolded into it with them. An insert under way with
// vi keys ends there, and the next text typed begins another
func (c *Composer) forget() {
	c.undo, c.redo, c.unfolded = nil, nil, nil
	c.vi.marked, c.vi.typing.ok = false, false
}

// Steps back or forward one edit, the prompt left behind recorded on the other trail. An undo past where an insert with vi keys began
// leaves that insert nothing to make one step of
func (c *Composer) swap(from, to *[]composerSnap) {
	n := len(*from)
	if n == 0 {
		return
	}
	entry := (*from)[n-1]
	*from = (*from)[:n-1]
	*to = append(*to, c.snap())
	c.restore(entry)
	if c.vi.marked && c.vi.mark >= len(c.undo) {
		c.vi.marked = false
	}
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

// entry builds the history entry for a prompt text with the chips for its labels and the files attached to it, the session, and the folder
// where the user typed it
func (c *Composer) entry(text string, files []attachment) Entry {
	return Entry{Text: text, Chips: c.chipsOf(text, files), Session: c.SessionID, Cwd: c.base(), At: time.Now().UnixMilli()}
}

// persist writes the bound session draft to disk when its text or attached files changed. It writes only the draft slot, so a recalled
// entry on screen leaves the draft unchanged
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

// drafts writes composer drafts off the UI loop, one write at a time, so the text typed last stays on disk however fast it comes and in
// whatever order the writes run
type drafts struct {
	mu sync.Mutex
	// pending has the draft waiting for each file. A nil draft removes the file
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

// recall moves through the history ring by d, clamped at both ends with the unsent draft past the newest entry. An older entry opens at its
// end and a newer entry at its start. The ring is read from the store when recall leaves the draft. An entry brings back its sent files,
// the draft brings back its own files, and the command reads the entry files again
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

// keepSlot keeps the text on screen in its source slot: the draft with its attached files, or an edited history entry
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
	// The paste chips in the line go with it and expand when it is sent, and the prompt clears its folded pastes after the send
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
	// The prompt stashed last comes back once the line went, when the setting asks for it, after the line took its own images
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

// sendFiles sends the message with its attached files, and first reads off the UI loop the bytes for recalled files that are still unread.
// A notice explains each file that cannot be read, and the message goes without that file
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

// without returns the commands for a message sent without the files in the notes: a notice that says why each file was left out, then the
// message
func without(notes []string, sent tea.Cmd) tea.Cmd {
	switch len(notes) {
	case 0:
		return sent
	case 1:
		return tea.Batch(wm.Notify(notes[0]+" "+lang.T("Sent the message without this attachment."), wm.Warn), sent)
	}
	return tea.Batch(wm.Notify(strings.Join(notes, " ")+" "+lang.T("Sent the message without these attachments."), wm.Warn), sent)
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// Reads an image file off the UI loop into an attachment for the next message
func (c *Composer) attach(path string) tea.Cmd {
	path = strings.TrimSpace(path)
	if path == "" {
		return wm.Notify(lang.T("Enter a file path."), wm.Warn)
	}
	path = fsx.ExpandHome(path)
	media, ok := imageTypes[strings.ToLower(filepath.Ext(filepath.Clean(path)))]
	if !ok {
		return wm.Notify(lang.T("Choose a PNG, JPEG, GIF or WebP image."), wm.Warn)
	}
	base, name, session := c.base(), filepath.Base(path), c.SessionID
	c.reading = append(c.reading, name)
	return func() tea.Msg {
		if !filepath.IsAbs(path) {
			// The process working folder replaces a base folder that the app does not give, and it is read here rather than on the UI loop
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
			// The prompt took the draft for another session while the file was read, so the file waits for the prompt in its own session
			if i < 0 && err == nil {
				if c.away == nil {
					c.away = map[string][]attachment{}
				}
				c.away[session] = append(c.away[session], attachment{Path: path, Media: media, Data: data})
				return nil
			}
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return wm.Notify(lang.T("File not found: %s.", path), wm.Error)
			case errors.Is(err, fs.ErrPermission):
				return wm.Notify(lang.T("Permission denied: %s.", path), wm.Error)
			case err != nil:
				return wm.Notify(lang.T("Could not read %s.", path), wm.Error)
			}
			c.attachments = append(c.attachments, attachment{Path: path, Media: media, Data: data})
			return tea.Batch(c.persist(), wm.Notify(lang.T("Attached %s, %s.", filepath.Base(path), lang.Window().Size(float64(len(data)))),
				wm.Success))
		}}
	}
}

// Attach attaches the image at path, like the attach command
func (c *Composer) Attach(path string) tea.Cmd { return c.attach(path) }

// base returns the base folder for relative attachment paths. It is empty while the app has no base folder, and then an attachment
// resolves against the process working folder when the composer reads it off the UI loop
func (c *Composer) base() string {
	if c.baseDir != nil {
		return c.baseDir()
	}
	return ""
}

// buttonLabel returns the send button, one arrow with a look that follows the session: dim on an empty prompt, a lit pill once there is
// something to send, a pulsing steer arrow while a reply runs and something is typed, a pulsing stop mark while a reply runs on an empty
// prompt and a cross while the session is out of reach. It always takes three cells so the input never re-wraps as the state changes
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

// sendLabel returns the send button and the cells it takes. It paints the button again only once its key changed, so a frame that leaves
// the button unchanged paints nothing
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

// emptyLine returns the line that an empty prompt shows. The line is only the prompt mark, dim or in the accent color while the composer
// has the focus.
func (c *Composer) emptyLine(w int) string {
	t := c.theme
	prompt := t.TextDim
	if c.focused {
		prompt = t.Accent
	}
	return render.Fit(lipgloss.NewStyle().Foreground(prompt).Render(c.ta.Prompt), w)
}

// noted reports whether a state of the prompt has its line above the prompt: vi keys, a hint that a screen set, or stashed messages.
// The row stays while the state lasts, so nothing moves when the line's words come and go.
func (c *Composer) noted() bool { return c.vi.on || c.Hint != "" || c.stash.Len() > 0 }

// noteText returns the text for the line above the prompt. While vi keys are on it starts with the mode and what is half typed, then a
// middle dot and the hint the line holds without vi keys.
func (c *Composer) noteText() string {
	hint := c.Hint
	if hint == "" {
		hint = c.stashHint()
	}
	switch {
	case !c.vi.on:
		return hint
	case hint == "":
		return c.viNote()
	}
	return c.viNote() + " · " + hint
}

// noteRows returns the hint line above the input at the width, wrapped whole from space.Lead to the pane's last text column, and laid out
// again only once its words, the width or the theme changed. It is empty while no state has a hint, and one row before the composer was
// ever fitted to a width.
func (c *Composer) noteRows(w int) []string {
	if !c.noted() {
		return nil
	}
	text := c.noteText()
	if n := &c.note; n.ok && n.text == text && n.w == w && n.themed == c.themed {
		return n.rows
	}
	// A pane too narrow for a column of text past space.Lead sets the hint at its first column
	lead, room := strings.Repeat(" ", space.Lead), paneLine(w)-space.Lead
	if room < 1 {
		lead, room = "", paneLine(w)
	}
	parts := []string{text}
	if w > 0 {
		parts = strings.Split(render.Wrap(text, room), "\n")
	}
	rows := make([]string, len(parts))
	for i, part := range parts {
		rows[i] = lead + render.Dim(part, c.theme)
	}
	// The vi mode's word stands out from the rest of the line
	if c.vi.on {
		if word := c.vi.word(); strings.HasPrefix(parts[0], word) {
			rows[0] = lead + lipgloss.NewStyle().Foreground(c.theme.Accent).Bold(true).Render(word) +
				render.Dim(strings.TrimPrefix(parts[0], word), c.theme)
		}
	}
	c.note = noteShot{ok: true, text: text, w: w, themed: c.themed, rows: rows}
	return rows
}

// Fit fits the input beside the send button in a composer w columns wide, wrapping the text there so the height reads true.
func (c *Composer) Fit(w int) int {
	_, bw := c.sendLabel()
	return c.fit(w, bw)
}

// fit fits the input beside a send button bw cells wide in a composer w columns wide, and wraps the text again only once what it was fitted
// for changed. The composer is a pane: the input starts at its mark column, and the send button ends at its last text column, short of the
// scrollbar's rail, buttonGap columns past the input.
func (c *Composer) fit(w, bw int) int {
	c.width = w
	line := paneLine(w)
	iw := line
	c.button = sendButton{}
	if line-bw-buttonGap >= minInputWidth {
		iw = line - bw - buttonGap
		c.button = sendButton{x: iw + buttonGap, w: bw}
	}
	c.inputW = iw
	bare := iw <= space.Lead
	key := inputFit{ok: true, iw: iw, themed: c.themed, focused: c.ta.Focused(), minRows: c.minRows, line: c.ta.Line(), col: c.ta.Column(),
		bare: bare}
	if key != c.fitted {
		if bare != c.bare {
			c.bare = bare
			c.prompted()
		}
		c.ta.SetWidth(iw)
		c.fitted = key
	}
	return iw
}

// inputKey returns the input's state now, which its drawn rows follow.
func (c *Composer) inputKey(w, h, iw int) inputKey {
	key := inputKey{w: w, h: h, iw: iw, value: c.ta.Value(), line: c.ta.Line(), col: c.ta.Column(), scroll: c.scroll,
		height: c.ta.Height(), focused: c.ta.Focused(), hint: c.Hint, themed: c.themed}
	key.from, key.to, key.selected = c.ta.Selection()
	if s := c.search; s != nil {
		key.search, key.label, key.query, key.caret = true, c.searchLabel(), s.query.Value(), s.query.Cursor()
	}
	return key
}

// View returns the composer h rows tall: the hint line directly above the input, then the input beside the send button. An input with
// more rows of text than it shows scrolls beside its scrollbar in the composer's rail. It draws the input's rows again only when its text,
// caret, scroll, selection, focus, search, size or theme changed, so a frame that only pulses the send button paints only the button.
func (c *Composer) View(w, h int) string {
	c.rebound()
	rows := max(h, 1)
	button, bw := c.sendLabel()
	iw := c.fit(w, bw)
	// The hint takes its own rows directly above the input, and the input keeps at least one row
	notes := c.noteRows(w)
	top := min(c.above(len(notes)), rows-1)
	c.top, c.shown, c.button.y = top, rows-top, top
	c.reveal(rows - top)
	key := c.inputKey(w, h-top, iw)
	if !c.drawn.ok || c.drawn.key != key {
		c.drawn = inputShot{ok: true, key: key}
		c.drawn.rows, c.drawn.total = c.input(rows-top, iw)
		c.drawn.cut = c.cut
		// The cursor depends only on the drawing key, so the composer places it once with the rows and returns it again while the rows stay
		// valid
		c.drawn.cursor = c.ta.Cursor()
	}
	c.cut = c.drawn.cut
	input := c.drawn.rows
	parts := make([]string, top, max(h, len(input)+top))
	copy(parts, notes)
	parts = append(parts, input...)
	if c.button.w > 0 && len(parts) > top {
		parts[top] += strings.Repeat(" ", buttonGap) + button
	}
	for len(parts) < h {
		parts = append(parts, "")
	}
	parts = parts[:h]
	c.inBar = c.inGrip.On(Scrollbar{Height: c.shown, Total: c.drawn.total, Offset: c.cut, Visible: c.shown})
	if !c.inBar.Scrolls() || w < render.ScrollbarWidth {
		c.inGrip.Drop()
		return strings.Join(parts, "\n")
	}
	copy(parts[top:], c.inSide.Lay(c.inBar, parts[top:], w, c.theme))
	return strings.Join(parts, "\n")
}

// reveal brings the caret's row into the input's rows rows when the text, the caret or the rows changed since it last did, and keeps the
// input's scroll within its rows of text. Between such changes the wheel and the scrollbar move the rows on their own.
func (c *Composer) reveal(rows int) {
	if key := (revealKey{value: c.ta.Value(), line: c.ta.Line(), col: c.ta.Column(), rows: rows}); key != c.revealed {
		c.revealed = key
		if cur := c.ta.Cursor(); cur != nil {
			c.scroll = min(c.scroll, cur.Y)
			c.scroll = max(c.scroll, cur.Y-rows+1)
		}
	}
	c.scroll = min(max(c.scroll, 0), max(c.ta.Height()-rows, 0))
}

// scrollInput moves the input's rows to start at row top of the text, kept within the text's rows.
func (c *Composer) scrollInput(top int) {
	c.scroll = min(max(top, 0), max(c.ta.Height()-c.shown, 0))
}

// input returns the input's rows fitted to iw, up to rows rows starting at the scroll, with the text's row count. cut keeps the rows
// scrolled off above for the cursor.
func (c *Composer) input(rows, iw int) ([]string, int) {
	input := strings.Split(c.ta.View(), "\n")
	total := len(input)
	c.cut = 0
	if len(input) > rows {
		c.cut = min(max(c.scroll, 0), len(input)-rows)
		input = input[c.cut : c.cut+rows]
	}
	if c.ta.LineCount() == 1 && c.ta.LineInfo().Height <= 1 {
		for i := 1; i < len(input); i++ {
			input[i] = ""
		}
	}
	if c.ta.Value() == "" && len(input) > 0 {
		input[0] = c.emptyLine(iw)
	}
	if c.search != nil && len(input) > 0 {
		input = append([]string{c.searchLine(iw)}, input...)[:len(input)]
	}
	for i := range input {
		input[i] = render.Fit(input[i], iw)
	}
	return input, total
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
	// A send returns vi keys to insert mode
	c.viBack()
	return c.submit(), true
}

// Popup returns the rows that the owner paints over the rows right above the composer, a gap above the composer's first row, in at most h
// rows, which are the rows above the composer: only rows for the current text, nil when closed or unfocused. The stash panel replaces the
// completion popup while the panel is open. Both fit the given rows, and their lines scroll beside the shared scrollbar when they run
// past them.
func (c *Composer) Popup(w, h int) []string {
	c.popItems, c.popBar = nil, panelBar{}
	// The popup is left out of a composer too narrow for a column of text and the blank after it inside the popup
	if w < popupLeast || h <= 0 {
		c.popGrip.Drop()
		return nil
	}
	if c.stash.Opened() && c.focused {
		rows, items := c.stashRows(w, h)
		c.popItems, c.popBar = items, c.stashed.bar
		return rows
	}
	comp := c.live()
	if comp == nil || !c.focused || len(comp.items) == 0 {
		c.popGrip.Drop()
		return nil
	}
	// The popup is drawn again only for other candidates, another highlight, size, theme or place of its lines, or another pointer on its
	// scrollbar
	if p := &c.popped; !p.ok || p.comp != comp || p.idx != comp.idx || p.w != w || p.h != h || p.themed != c.themed || p.top != c.popTop ||
		p.grip != c.popGrip {
		rows, items, bar := c.popup(comp, w, h)
		c.popped = popupShot{ok: true, comp: comp, idx: comp.idx, w: w, h: h, themed: c.themed, top: c.popTop, grip: c.popGrip, rows: rows,
			items: items, bar: bar}
	}
	c.popItems, c.popBar = c.popped.items, c.popped.bar
	return slices.Clone(c.popped.rows)
}

// PopupClick takes a click at column x on a popup row, counted from the first row that Popup last returned. A click on a candidate puts the
// candidate in, like the accept key, a click on a stashed prompt restores it, and a click on the scrollbar pages the lines from a cap or
// grabs the thumb from the track, which the owner's drag then moves (PopupHeld, PopupDrag). It reports false when the row is past the
// popup and true when the row is in it, so a click on a heading never reaches the transcript under the popup.
func (c *Composer) PopupClick(x, row int) (tea.Cmd, bool) {
	if row < 0 || row >= len(c.popItems) {
		return nil, false
	}
	if b := c.popBar; b.shown && x >= b.x && row >= b.first && row < b.first+b.bar.Height {
		c.barClick(row - b.first)
		return nil, true
	}
	item := c.popItems[row]
	if item < 0 {
		return nil, true
	}
	if c.stash.Opened() {
		c.stash.at = c.stash.clamp(item)
		return c.Action("stash.restore"), true
	}
	comp := c.live()
	if comp == nil || comp.info || item >= len(comp.items) {
		return nil, true
	}
	comp.idx, comp.moved = item, true
	return c.Action("complete.accept"), true
}

// barClick takes a click on row y on the popup's scrollbar: a cap pages the stash panel's lines, or moves the completion highlight a page,
// and the track grabs the thumb, which the drag then moves (PopupDrag): on the thumb the lines stay, and beside it the thumb's middle jumps
// to the pressed place.
func (c *Composer) barClick(y int) {
	b := c.popBar
	hit, top := c.popGrip.Press(c.popupBar(), y)
	page := max(b.bar.Visible-1, 1)
	if c.stash.Opened() {
		maxTop := max(b.bar.Total-b.bar.Visible, 0)
		switch hit {
		case ScrollPageUp:
			c.stashTop = max(c.stashTop-page, 0)
		case ScrollPageDown:
			c.stashTop = min(c.stashTop+page, maxTop)
		case ScrollJump:
			c.stashTop = min(max(top, 0), maxTop)
		}
		return
	}
	comp := c.live()
	if comp == nil || comp.info || len(comp.items) == 0 {
		return
	}
	switch hit {
	case ScrollPageUp:
		comp.idx = max(comp.idx-page, 0)
	case ScrollPageDown:
		comp.idx = min(comp.idx+page, len(comp.items)-1)
	case ScrollJump:
		c.popupTo(comp, top)
		return
	}
	comp.moved = true
}

// popupBar returns the scrollbar beside the popup's lines as last drawn, at the lines' place now and lit where the pointer is on it.
func (c *Composer) popupBar() Scrollbar {
	b := c.popGrip.On(c.popBar.bar)
	at := c.popTop
	if c.stash.Opened() {
		at = c.stashTop
	}
	b.Offset = min(max(at, 0), max(b.Total-b.Visible, 0))
	return b
}

// popupTo shows the completion popup's lines from line top on. When the highlighted candidate left the visible lines, the highlight moves
// onto the first candidate that starts among them.
func (c *Composer) popupTo(comp *completion, top int) {
	b := c.popBar
	c.popTop = min(max(top, 0), max(len(b.lines)-b.bar.Visible, 0))
	end := min(c.popTop+b.bar.Visible, len(b.lines))
	first, last := slices.Index(b.lines, comp.idx), -1
	for i := first; i >= 0 && i < len(b.lines) && b.lines[i] == comp.idx; i++ {
		last = i
	}
	if first < c.popTop || last >= end {
		for at := c.popTop; at < end; at++ {
			if item := b.lines[at]; item >= 0 && (at == 0 || b.lines[at-1] != item) {
				comp.idx = item
				break
			}
		}
		comp.moved = true
	}
	c.popSeen = popSeen{comp: comp, idx: comp.idx}
}

// PopupHeld reports whether the popup's scrollbar thumb is held through a drag, which its owner then passes on with PopupDrag.
func (c *Composer) PopupHeld() bool { return c.popGrip.Holding() }

// PopupDrag moves the popup's scrollbar thumb, held through a drag, to row, counted from the first row that Popup last returned, wherever
// the pointer is. pressed is false when the pointer moved with no button down, and then the thumb is released. It reports whether the
// thumb is held.
func (c *Composer) PopupDrag(row int, pressed bool) bool {
	top, held := c.popGrip.Drag(c.popupBar(), row-c.popBar.first, pressed)
	if !held {
		return false
	}
	if c.stash.Opened() {
		c.stashTop = top
		return true
	}
	if comp := c.live(); comp != nil && !comp.info && len(comp.items) > 0 {
		c.popupTo(comp, top)
	}
	return true
}

// PopupHover lights the part of the popup's scrollbar under the pointer at column x on row, counted from the first row that Popup last
// returned, and reports whether the lit part changed. A row of -1 means the pointer left the popup.
func (c *Composer) PopupHover(x, row int) bool {
	b := c.popBar
	on := b.shown && row >= 0 && x >= b.x && row >= b.first && row < b.first+b.bar.Height
	return c.popGrip.Hover(c.popupBar(), row-b.first, on)
}

// PopupWheel takes a wheel step over the popup, down for a positive step: it scrolls the stash panel's lines by step (clamped to valid
// bounds), and moves the completion highlight by step. It reports false while no popup shows, and true while a popup shows, so the step
// never scrolls the transcript under the popup.
func (c *Composer) PopupWheel(step int) (tea.Cmd, bool) {
	switch {
	case len(c.popItems) == 0:
		return nil, false
	case step == 0:
		return nil, true
	case c.stash.Opened():
		maxTop := max(c.popBar.bar.Total-c.popBar.bar.Visible, 0)
		c.stashTop = min(max(c.stashTop+step, 0), maxTop)
		return nil, true
	case !c.Completing():
		return nil, true
	}
	if comp := c.live(); comp != nil && !comp.info && len(comp.items) > 0 {
		comp.idx = min(max(comp.idx+step, 0), len(comp.items)-1)
		comp.moved = true
	}
	return nil, true
}

// panelLine is a line in a surface panel's body: its styled text, which ends at the panel's text column, its plain text, the item it shows
// (-1 for a line without an item), and whether it is lit, which paints its plain text on the highlight across the panel.
type panelLine struct {
	text, plain string
	item        int
	lit         bool
}

// panelBar is the scrollbar beside a surface panel's body as last laid out: whether it shows, its first column, its first row on the
// panel, the scrollbar itself, and every body line's item (-1 for a line without an item).
type panelBar struct {
	shown    bool
	x, first int
	bar      Scrollbar
	lines    []int
}

// panel lays a surface panel out w columns wide in at most h rows: the head rows, the body's lines from line top on in the rows that the
// head, the foot and the panel's edges leave, most rows at most, beside the shared scrollbar in the panel's last column while the body runs
// past them, then the foot rows, set off from the window's rows (panelled). The head and foot rows come padded to the panel's width. It
// returns the rows, each row's item, the first body line shown, kept within the body, and the scrollbar beside the body.
func (c *Composer) panel(head []string, body []panelLine, foot []string, w, h, most, top int) ([]string, []int, int, panelBar) {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	lit := lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	edges := space.Gap + 2*space.InsetY
	rows := min(len(body), max(most, 1), max(h-edges-len(head)-len(foot), 1))
	top = min(max(top, 0), max(len(body)-rows, 0))
	// The lines and a lit line's light end before the rail, and the rail's columns stay the surface's whether or not the bar shows
	width := paneLine(w)
	var bar panelBar
	if len(body) > rows && w >= render.ScrollbarWidth {
		bar = panelBar{shown: true, x: width, first: space.Gap + space.InsetY + len(head),
			bar: c.popGrip.On(Scrollbar{Height: rows, Total: len(body), Offset: top, Visible: rows}), lines: make([]int, len(body))}
		for i, l := range body {
			bar.lines[i] = l.item
		}
	}
	var col []string
	if bar.shown {
		col = bar.bar.Column(t)
	}
	surface := lipgloss.NewStyle().Background(t.Surface)
	rail := base.Render(strings.Repeat(" ", max(w-width, 0)))
	out := slices.Clone(head)
	items := make([]int, len(head), len(head)+rows+len(foot))
	for i := range items {
		items[i] = -1
	}
	for k, l := range body[top : top+rows] {
		row := l.text + base.Render(strings.Repeat(" ", max(width-ansi.StringWidth(l.text), 0)))
		if l.lit {
			row = lit.Render(render.Fit(l.plain, width))
		}
		if bar.shown {
			row += base.Render(strings.Repeat(" ", max(w-width-render.BarWidth, 0))) + render.Paint(surface, col[k])
		} else {
			row += rail
		}
		out, items = append(out, row), append(items, l.item)
	}
	for range foot {
		items = append(items, -1)
	}
	rowsOut, itemsOut := c.panelled(append(out, foot...), items, w)
	return rowsOut, itemsOut, top, bar
}

// popup returns the candidates' completion rows in a popup w columns wide and at most h rows tall, the candidate that each row shows, -1
// for any other row, and the scrollbar beside the candidates. The rows span the popup on its surface, their text runs between the blanks
// that panelText leaves inside it, and panelled sets the popup off from the window's rows. Every name shows whole: a name wider than the
// text wraps over more lines, and a description shows whole beside its name or, when any description does not fit beside its name, under
// the candidates for the highlighted candidate only.
func (c *Composer) popup(comp *completion, w, h int) ([]string, []int, panelBar) {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	dim := lipgloss.NewStyle().Foreground(t.TextDim).Background(t.Surface)
	lead, text := panelText(w)
	room := max(text-len(lead), 1)
	// The names take the longest name's width, so their column stays still as the rows scroll
	names := 0
	for _, item := range comp.items {
		names = max(names, ansi.StringWidth(ansi.Strip(item)))
	}
	said := func(i int) string {
		if i < len(comp.descs) {
			return ansi.Strip(comp.descs[i])
		}
		return ""
	}
	whole := names <= room
	for i := range comp.items {
		if desc := said(i); desc != "" && names+render.ColumnGap+ansi.StringWidth(desc) > room {
			whole = false
		}
	}
	// The popup has each candidate's lines, and a group heading over each group's first candidate once the candidates come in more than one
	// group
	headed := slices.ContainsFunc(comp.groups, func(group string) bool { return group != comp.groups[0] })
	var body []panelLine
	at, end := 0, 0
	for i := range comp.items {
		if headed && (i == 0 || comp.groups[i] != comp.groups[i-1]) {
			for _, part := range strings.Split(render.Wrap(lang.Upper(comp.groups[i]), room), "\n") {
				body = append(body, panelLine{text: dim.Bold(true).Render(lead + part), plain: lead + part, item: -1})
			}
		}
		lit := i == comp.idx && !comp.info
		if i == comp.idx {
			at = len(body)
		}
		name := ansi.Strip(comp.items[i])
		parts := []string{name}
		if ansi.StringWidth(name) > room {
			parts = strings.Split(render.Wrap(name, room), "\n")
		}
		for k, part := range parts {
			plain, styled := lead+part, base.Render(lead+part)
			if meta := said(i); k == 0 && meta != "" && whole {
				gap := strings.Repeat(" ", names-ansi.StringWidth(part)+render.ColumnGap)
				plain, styled = plain+gap+meta, styled+base.Render(gap)+dim.Render(meta)
			}
			body = append(body, panelLine{text: styled, plain: plain, item: i, lit: lit})
		}
		if i == comp.idx {
			end = len(body) - 1
		}
	}
	var foot []string
	if !whole {
		// As many lines as the longest description wraps to, so the popup keeps its height as the highlight moves, a block apart from the rows
		wrapped := func(desc string) []string { return strings.Split(render.Wrap(desc, room), "\n") }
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
		if under > 0 {
			for range space.Gap {
				foot = append(foot, base.Render(strings.Repeat(" ", w)))
			}
		}
		for i := range under {
			line := ""
			if i < len(now) {
				line = now[i]
			}
			foot = append(foot, dim.Render(render.Fit(lead+line, w)))
		}
	}
	// Other candidates show from their first line. A highlight that moved, or other candidates, bring every line of the highlighted
	// candidate into view, or its first lines when it is taller than the visible lines, and the heading over it while it leads its group.
	// Any other drawing keeps the lines where the scrollbar left them
	rows := min(len(body), popupRows, max(h-space.Gap-2*space.InsetY-len(foot), 1))
	top := c.popTop
	if seen := (popSeen{comp: comp, idx: comp.idx}); seen != c.popSeen {
		if seen.comp != c.popSeen.comp {
			top = 0
		}
		c.popSeen = seen
		if end >= top+rows {
			top = end - rows + 1
		}
		if at < top {
			top = at
		}
		if at > 0 && body[at-1].item < 0 && at-1 < top && end-(at-1) < rows {
			top = at - 1
		}
	}
	out, items, top, bar := c.panel(nil, body, foot, w, h, popupRows, top)
	c.popTop = top
	return out, items, bar
}

// panelText returns the blanks that set a surface panel's text at its text column, and the text's end column: space.Lead, and the pane's
// last text column, so the surface stays blank over the rail's columns at the right, where the panel's scrollbar shows. A panel too narrow
// for one column of text past space.Lead sets its text at its first column.
func panelText(w int) (string, int) {
	text := min(paneLine(w), w-1)
	if text <= space.Lead {
		return "", max(text, 1)
	}
	return strings.Repeat(" ", space.Lead), text
}

// panelled returns a surface panel's rows, such as the completion popup rows, with space.InsetY surface rows above and under them, so no
// text meets the panel's top or bottom edge, and space.Gap blank rows above everything, which part the panel from the window rows under
// it. Each added row's item is -1.
func (c *Composer) panelled(rows []string, items []int, w int) ([]string, []int) {
	fill := lipgloss.NewStyle().Background(c.theme.Surface).Render(strings.Repeat(" ", w))
	out := make([]string, 0, len(rows)+space.Gap+2*space.InsetY)
	shows := make([]int, 0, cap(out))
	for range space.Gap {
		out, shows = append(out, ""), append(shows, -1)
	}
	for range space.InsetY {
		out, shows = append(out, fill), append(shows, -1)
	}
	out, shows = append(out, rows...), append(shows, items...)
	for range space.InsetY {
		out, shows = append(out, fill), append(shows, -1)
	}
	return out, shows
}

// OverlayPopup paints the completion popup over the last rows above the composer and leaves the layout unchanged. Popup fits the popup into
// those rows, so a popup taller than them, which would lose its first rows here, never comes.
func OverlayPopup(above []string, popup []string) []string {
	if len(popup) == 0 || len(above) == 0 {
		return above
	}
	popup = popup[max(len(popup)-len(above), 0):]
	copy(above[len(above)-len(popup):], popup)
	return above
}

// Cursor returns the cursor inside the input, or on the search line while a search runs. The input starts under the hint line and its gap.
// With vi keys on the cursor is a block in normal mode, an underline in replace mode and a bar in a visual mode, and while a vi search is
// typed it is a bar after the search on the line above the input.
func (c *Composer) Cursor() *tea.Cursor {
	if !c.focused {
		return nil
	}
	if c.search != nil {
		_, caret := c.search.query.Line(max(c.inputW-c.searchLabelWidth(c.inputW), 1))
		return tea.NewCursor(min(c.searchLabelWidth(c.inputW)+caret, max(c.inputW-1, 0)), c.top)
	}
	if c.vi.on && c.vi.cmd.asking != 0 && c.top > 0 {
		cur := tea.NewCursor(c.viCaret())
		cur.Shape = tea.CursorBar
		return cur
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
	cur.Y += c.top - c.cut
	// A caret on a row scrolled out of sight does not show the cursor
	if cur.Y < c.top || cur.Y >= c.top+c.shown {
		return nil
	}
	cur.Shape = c.viShape(cur.Shape)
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
	// Image names that the prompt labels attach when the prompt is sent
	if names := c.labelled(); len(names) > 0 {
		parts = append(parts, lang.N(len(names), "%s attached", "%s attached", said.List(names...)))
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
	// at is the ring index for the match on screen, or len(ring) while nothing matches
	at          int
	saved       string
	savedCursor int
	// mine reports whether the search covers only the bound session prompts
	mine bool
	// Text of each ring entry in lower case, folded the first time the search looks at it, and whether it was, so a key typed into the
	// query or a frame drawn while the search runs does not fold any entry again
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

// startSearch starts a reverse search from the current prompt over the prompts from every session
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

// ViContext returns the key context the prompt wants in front of its card's own, or an empty string for none: none while vi keys are off
// or while the stash, the completion popup or the history search has the keys. keys.ViInsert in insert, replace and a visual mode, while a
// search is typed, and in normal mode while a command is half typed (a count, an operator, a register, a key that waits for a character),
// so Esc reaches the prompt before the session; keys.ViNormal in normal mode otherwise.
func (c *Composer) ViContext() string {
	if !c.keys.Vi() || c.stash.Opened() || c.Completing() || c.search != nil {
		return ""
	}
	if v := &c.vi; v.on && v.mode == viNormal && !v.pending() {
		return keys.ViNormal
	}
	return keys.ViInsert
}

// matches reports whether ring entry i matches the search: its text has the query, and its session is the bound session while the search
// keeps to that session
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

// searchFrom shows the newest match at or before index i, and keeps the current match when nothing older matches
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

// searchTyped takes typed or pasted text into the query. The search narrows from the current match and otherwise from the newest entry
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

// keepMatch ends the search and makes the current match the slot under edit, with its sent files, or the draft past the newest entry when
// nothing matched. The command reads the match files again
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

// searchHead returns what leads the search line in w columns: the search mark in the mark column, then at space.Lead the label and a blank
// before the query. A line too narrow for the whole label beside the narrowest query leaves the label out.
func (c *Composer) searchHead(w int) string {
	glyph := c.theme.Glyphs.Search
	accent := lipgloss.NewStyle().Foreground(c.theme.Accent)
	head := accent.Render(glyph) + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(glyph), 1))
	if label := c.searchLabel() + " "; ansi.StringWidth(head)+ansi.StringWidth(label)+textLeast <= w {
		head += accent.Render(label)
	}
	return head
}

// searchLabelWidth returns the columns that the head of the search line takes before the query in w columns.
func (c *Composer) searchLabelWidth(w int) int {
	return ansi.StringWidth(c.searchHead(w))
}

// searchLabel returns the search line label, which shows the search scope and whether the current entry matches the query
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

// searchLine returns the line that the composer shows while a search runs: the head and the query
func (c *Composer) searchLine(w int) string {
	query, _ := c.search.query.Line(max(w-c.searchLabelWidth(w), 1))
	return render.Fit(c.searchHead(w)+query, w)
}
