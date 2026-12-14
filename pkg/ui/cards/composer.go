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
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// maxInputRows is the maximum height before the prompt input begins scrolling.
const maxInputRows = 6

// minInputRows is the minimum row count preserved for the input area.
const minInputRows = 2

// maxPopupRows limits how many rows the completion popup displays.
const popupRows = 8

// popupLeast is the minimum popup width: one text column plus trailing padding inside the popup surface.
const popupLeast = 1 + litEdge

// minInputWidth is the minimum input width alongside the send button; narrower widths omit the button.
const minInputWidth = 12

// buttonGap is the space in columns between the input box and the send button.
const buttonGap = render.ColumnGap

// paneLine returns the mark column and rightmost text column within a pane of width w,
// reserving the trailing scrollbar rail so layout does not shift when scrollbars toggle.
func paneLine(w int) int { return max(w-space.Rail, 1) }

// pendingRead tracks an in-flight async attachment read by unique ID and display filename.
type pendingRead struct {
	id   uint64
	name string
}

// Attachment represents a file attached to the next prompt.
type attachment struct {
	Path  string
	Media string
	Data  []byte
}

// completion stores the active completion offers, selection index, and replacement offset for a prompt string.
type completion struct {
	value   string
	items   []string
	descs   []string
	texts   []string
	groups  []string
	idx     int
	replace int
	// Whether the selection was moved explicitly, so Enter accepts the item outside slash commands.
	moved bool
	// info is true when all offers are informational only, letting keys pass through to the input.
	info bool
}

// Offer is a completion candidate inserted from the replacement offset; empty insert text denotes an informational row.
type Offer struct {
	Text    string
	Display string
	Meta    string
	// Group labels the candidate section; headings appear when multiple groups are present.
	Group string
}

// Span represents pasted text or an attached file referenced by a prompt label and persisted in history/drafts.
type Chip struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Text  string `json:"text,omitempty"`
	Path  string `json:"path,omitempty"`
	Mime  string `json:"mime,omitempty"`
}

// Entry represents a sent prompt or draft along with its chip spans, session ID, working directory, and timestamp.
type Entry struct {
	Text    string `json:"text"`
	Chips   []Chip `json:"chips,omitempty"`
	Session string `json:"sid,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	At      int64  `json:"ts,omitempty"`
}

// History stores shared prompt history read during recall.
type History interface {
	// Entries oldest first
	Entries() []Entry
	// Append appends a sent prompt, deduplicating against older matching entries.
	Add(Entry)
}

// sendBtn tracks the clickable send button coordinates relative to the composer.
type sendButton struct {
	x, y, w int
}

// undoLimit limits how many snapshots the undo history retains.
const undoLimit = 200

// Total byte budget across all retained undo snapshots.
const undoBytes = 4 << 20

// composerSnap captures prompt text and cursor rune offset for undo/redo.
type composerSnap struct {
	value  string
	cursor int
}

// Composer provides a multi-line prompt input with shared history, completion popup, attachments, and per-session drafts.
type Composer struct {
	ta      textarea.Model
	focused bool
	// ring snapshots history entries when recall leaves the draft until the next send or draft return.
	ring   []Entry
	cursor int
	draft  string
	// edits preserves in-progress edits on recalled entries until the next send.
	edits map[int]string
	// draftFiles preserves the draft's attached files while browsing recalled history entries.
	draftFiles []attachment
	// away stores files loaded asynchronously for a session after the composer switched to another session.
	away        map[string][]attachment
	awayReading map[string][]pendingRead
	readSeq     uint64
	// Reverse history search state while active.
	search      *historySearch
	comp        *completion
	quiet       string
	attachments []attachment
	dir         string
	draftPath   string
	drafts      drafts
	// last and lastFiles store the draft text and attachment paths last written to disk.
	last      string
	lastFiles []string
	baseDir   func() string
	theme     theme.Theme
	keys      *keys.Map
	busy      bool
	button    sendButton
	// cut tracks the first visible row at the last draw; scroll is the target top row updated by wheel/scrollbar
	// and caret tracking (revealed). inBar, inGrip, and inSide cache the input scrollbar state and row rects.
	cut      int
	scroll   int
	revealed revealKey
	inBar    Scrollbar
	inGrip   Grip
	inSide   render.Scrolled
	// selecting is true while dragging a text selection in the input.
	selecting bool
	// popGrip tracks popup scrollbar pointer state; popTop is the first visible popup line (tracked via popSeen).
	popGrip Grip
	popTop  int
	popSeen popSeen
	// shown is the rendered input row count, and top is its starting row below the hint line.
	shown, top int
	// width is the last fitted composer width, inputW is the text width, and bare omits the prompt marker when too narrow.
	width, inputW int
	bare          bool
	// popItems maps each rendered popup row to its item index (-1 for headings/descriptions); popBar caches the popup scrollbar.
	popItems   []int
	popBar     panelBar
	undo, redo []composerSnap
	// Revision counter incremented whenever the draft is replaced wholesale rather than edited in place.
	revision int
	// minRows sets the minimum number of input rows to display.
	minRows   int
	SessionID string
	// History provides shared prompt recall storage; nil disables persistent history.
	History History
	// Volatile disables writing drafts and history to disk.
	Volatile func() bool
	// Literal sends input lines directly to the application without command parsing.
	Literal bool
	// Drops enables handling dropped file paths as image attachments or Mention text (drop.go).
	Drops   bool
	Mention func(path string, folder bool) string
	// Pasted sets the directory for pasted clipboard images and rendered PDF pages; empty defaults to os.TempDir.
	Pasted string
	// warned tracks whether the full clipboard setup warning has already been shown.
	warned bool
	// Pages handles dropped PDFs as page images or extracted text; nil keeps them as Mention file links (pdf.go).
	Pages func(path, pages string) tea.Cmd
	// Hint overrides the default command/palette hint shown on an empty prompt.
	Hint string
	// suggested is the text suggested after the cursor (SetSuggestion). It is drawn dimmed and is no part of the value.
	suggested string
	// Complete inserts the selected completion offer from its replacement offset.
	Apply func(text string, replace int) tea.Cmd
	// Prepare rewrites the draft before submission.
	Sending func()
	// Steer stops the active response when clicked on an empty prompt.
	OnStop func() tea.Cmd
	// Offline reports whether the session is disconnected, disabling submission on the send button.
	Offline bool
	// pulseStep counts send button animation frames updated by Animate.
	Phase int
	// pulseAt tracks elapsed animation seconds since the reply started.
	pulse float64
	// themed, drawn, and popped cache the active theme revision and last rendered input and popup frames.
	themed uint64
	drawn  inputShot
	popped popupShot
	// fitted and pill cache the last input layout fit and painted send button.
	fitted inputFit
	pill   buttonShot
	// reading lists image loads currently in flight for the bound session.
	reading []pendingRead
	// stash stores stashed drafts (stash.go); stashPath sets the disk path (empty = memory-only); stashRead drops stale async loads.
	stash     Stash
	stashPath string
	stashRead int
	// stashed, stashTop, and stashSeen cache the rendered stash popup, scroll position, and target highlight key.
	stashed   stashShot
	stashTop  int
	stashSeen [2]int
	// Settings looks up kit setting values for stash restore and paste folding behavior; nil uses defaults.
	Settings func() map[string]string
	// folded holds folded paste chips (fold.go); unfolded tracks the expanded paste span and its snapshot text.
	folded     []Chip
	unfolded   *foldSpan
	unfoldedAt string
	// typedAt records the timestamp of the last user edit (zero if unedited).
	typedAt time.Time
	// note caches the hint rows above the prompt.
	note noteShot
	// vi stores vi mode state (vi.go); bound caches the keymap version to detect binding/vi changes on draw.
	vi    vi
	bound uint64
}

// revealKey caches the input state when scroll last tracked the caret so changes bring it back into view.
type revealKey struct {
	value     string
	line, col int
	rows      int
}

// popSeen tracks the completion candidates and selection when the popup last scrolled to the selected item.
type popSeen struct {
	comp *completion
	idx  int
}

// noteShot caches the rendered hint lines above the prompt along with width and theme.
type noteShot struct {
	ok     bool
	text   string
	w      int
	themed uint64
	rows   []string
}

// TypedAt returns the timestamp of the last edit, or zero before the first edit.
func (c *Composer) TypedAt() time.Time { return c.typedAt }

// inputFit caches the layout parameters of the last textarea fit; text area already re-wraps on edits other than DeleteSelection.
type inputFit struct {
	ok        bool
	iw        int
	themed    uint64
	focused   bool
	minRows   int
	line, col int
	bare      bool
}

// buttonKey caches the inputs that affect send button rendering.
type buttonKey struct {
	themed               uint64
	offline, busy, empty bool
	phase                int
}

// buttonShot caches the painted send button cells and key.
type buttonShot struct {
	ok    bool
	key   buttonKey
	label string
	width int
}

// pulseRate is the send button pulse frame rate in Hz.
const pulseRate = 12

// inputKey caches the inputs that affect input row rendering.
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
	suggested                 string
}

// inputShot caches rendered input rows, total line count, hidden top rows, and cursor position.
type inputShot struct {
	ok     bool
	key    inputKey
	rows   []string
	total  int
	cut    int
	cursor *tea.Cursor
}

// popupShot caches the rendered completion popup lines, inputs, and per-row item mapping.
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

// DraftPath returns the draft file path for session under dir.
func DraftPath(dir, sessionID string) string {
	return filepath.Join(dir, "drafts", sessionID+".json")
}

// NewComposer creates a Composer using keymap km, storing per-session drafts in dir (empty disables disk drafts)
// and completing paths relative to base.
func NewComposer(t theme.Theme, km *keys.Map, dir string, base func() string) *Composer {
	ta := textarea.New()
	ta.Prompt = promptMark(t)
	ta.Placeholder = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.DynamicHeight = true
	ta.MinHeight = minInputRows
	// Grow the textarea to fit all content; the composer caps visible rows at maxInputRows and scrolls.
	ta.MaxHeight = 0
	ta.SetHeight(minInputRows)
	ta.SetVirtualCursor(false)
	c := &Composer{ta: ta, baseDir: base, keys: km, dir: dir, minRows: minInputRows}
	c.Rebind()
	c.SetTheme(t)
	c.last = c.ta.Value()
	return c
}

// SetDraftDir updates the draft storage directory (empty stores drafts only in memory).
func (c *Composer) SetDraftDir(dir string) { c.dir = dir }

// Bind attaches the composer to a session, migrating pre-bind text or swapping saved session drafts.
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
	// Keep attachments with their session draft; deliver async files loaded for a session after switching away.
	if len(c.reading) > 0 {
		if c.awayReading == nil {
			c.awayReading = map[string][]pendingRead{}
		}
		c.awayReading[prev] = append(c.awayReading[prev], c.reading...)
	}
	c.attachments, c.reading = nil, c.awayReading[sessionID]
	delete(c.awayReading, sessionID)
	c.last, c.lastFiles = "", nil
	parked := c.away[sessionID]
	delete(c.away, sessionID)
	return c.loadDraft(parked)
}

// ComposerMsg carries an async composer result (loaded draft or image) back to Update on the UI loop.
type ComposerMsg struct {
	composer *Composer
	apply    func() tea.Cmd
}

// loadDraft reads the bound session's draft asynchronously and applies it unless superseded by user edits or session changes.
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

// readDraft reads a persisted draft file, returning false if missing.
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

// Rebind updates input keybindings from the keymap and toggles vi mode.
func (c *Composer) Rebind() {
	c.ta.KeyMap = editingKeys(c.keys)
	c.bound = c.keys.Version()
	c.viSwitch(c.keys.Vi())
}

// rebound refreshes keybindings when the keymap version has changed.
func (c *Composer) rebound() {
	if c.keys.Version() != c.bound {
		c.Rebind()
	}
}

// editingKeys builds textarea keybindings from the shared keymap text context and prompt row motion.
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

// promptMark formats the prompt marker padded to space.Lead.
func promptMark(t theme.Theme) string {
	return t.Glyphs.Prompt + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(t.Glyphs.Prompt), 1))
}

// SetTheme applies theme colors to the input.
func (c *Composer) SetTheme(t theme.Theme) {
	c.ta.SetStyles(editorStyles(t))
	c.theme = t
	c.themed++
	c.prompted()
}

// prompted prepends the prompt marker on the first row and matching padding on subsequent rows,
// omitting the marker if the viewport is too narrow to leave a text column past space.Lead.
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

// editorStyles returns textarea styles for theme with an unstyled cursor line.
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

// SetBusy updates whether a response is active so the send button shows stop/steer controls.
func (c *Composer) SetBusy(on bool) { c.busy = on }

// Animate advances the send button pulse during streaming, returning true if the button appearance changed.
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

// Awake reports whether the send button is actively pulsing.
func (c *Composer) Awake() bool { return c.busy && !c.Offline && !c.theme.Plain }

// Value returns the current prompt text.
func (c *Composer) Value() string { return c.ta.Value() }

// Revision returns a counter incremented on every wholesale draft replacement so stale async work can detect obsolescence.
func (c *Composer) Revision() int { return c.revision }

// SetSuggestion sets the text suggested after the cursor, or clears it with "". It is drawn dimmed after the text while the cursor
// stands at the end and no completion menu is open, and Right or line end there takes it. Any edit drops it. The suggestion comes
// from the server, so escape sequences, control and bidirectional characters are removed before it is drawn, and a suggestion that
// spans lines is dropped.
func (c *Composer) SetSuggestion(suffix string) {
	suffix = term.StripToolMetadata(term.SanitizeDisplay(suffix))
	if strings.ContainsAny(suffix, "\n\r") {
		suffix = ""
	}
	c.suggested = strings.ReplaceAll(suffix, "\t", " ")
}

// Suggestion returns the text suggested after the cursor, or "" when there is none.
func (c *Composer) Suggestion() string { return c.suggested }

// shownSuggestion returns the suggestion when it is drawn now: the cursor stands at the end of the text, nothing is selected, and
// no completion menu, history search or vi command mode takes the keys.
func (c *Composer) shownSuggestion() string {
	if c.suggested == "" || c.search != nil || c.live() != nil || c.vi.on && c.vi.mode != viInsert || c.ta.HasSelection() ||
		c.snap().cursor != utf8.RuneCountInString(c.ta.Value()) {
		return ""
	}
	return c.suggested
}

// suggest draws the suggestion after the cursor in the input rows, clipped to width iw. Rows are the textarea's rows with the
// first cut rows scrolled away.
func (c *Composer) suggest(rows []string, iw int) {
	suggestion := c.shownSuggestion()
	cur := c.ta.Cursor()
	if suggestion == "" || cur == nil {
		return
	}
	at := cur.Y - c.cut
	if at < 0 || at >= len(rows) || cur.X >= iw {
		return
	}
	shown := ansi.Truncate(suggestion, iw-cur.X, "")
	rows[at] = ansi.Truncate(rows[at], cur.X, "") + lipgloss.NewStyle().Foreground(c.theme.TextDim).Faint(true).Render(shown)
}

// SetValue replaces the prompt text, moves the cursor to the end, closes completion, and resets recall to the draft slot.
func (c *Composer) SetValue(text string) tea.Cmd {
	c.revision++
	c.suggested = ""
	c.forget()
	c.ta.SetValue(text)
	c.ta.MoveToEnd()
	c.comp = nil
	c.leaveRing()
	return c.persist()
}

// SetValueAt replaces the prompt text and moves the cursor to rune offset offset.
func (c *Composer) SetValueAt(text string, offset int) tea.Cmd {
	c.revision++
	c.suggested = ""
	c.forget()
	c.restore(composerSnap{value: text, cursor: offset})
	c.comp = nil
	c.leaveRing()
	return c.persist()
}

// Insert inserts text at the cursor as if typed.
func (c *Composer) Insert(text string) tea.Cmd {
	before := c.snap()
	c.ta.InsertString(text)
	c.tracked(before)
	c.follow()
	return c.persist()
}

// Append appends text at the end of the prompt and moves the cursor after it.
func (c *Composer) Append(text string) tea.Cmd {
	c.ta.MoveToEnd()
	return c.Insert(text)
}

// Selection represents a selected range of prompt text.
type Selection struct {
	Text       string
	start, end textarea.Position
}

// Selection returns the selected prompt span, or false if none is active.
func (c *Composer) Selection() (Selection, bool) {
	start, end, ok := c.ta.Selection()
	if !ok {
		return Selection{}, false
	}
	return Selection{Text: c.ta.SelectedText(), start: start, end: end}, true
}

// Cut removes span if it is still selected (used after copying to the clipboard).
func (c *Composer) Cut(span Selection) tea.Cmd {
	now, ok := c.Selection()
	if !ok || now != span {
		return nil
	}
	before := c.snap()
	c.ta.DeleteSelection()
	// Textarea does not automatically re-wrap after DeleteSelection, so re-fit explicitly.
	c.fitted.ok = false
	c.tracked(before)
	return c.persist()
}

// Holds reports whether (x, y) hits the rendered input box or its scrollbar.
func (c *Composer) Holds(x, y int) bool {
	return c.search == nil && (x >= 0 && x < c.inputW && y >= c.top && y < c.top+c.shown || c.onInputBar(x, y))
}

// onInputBar reports whether (x, y) is on the input scrollbar rail while scrollable.
func (c *Composer) onInputBar(x, y int) bool {
	return c.width >= render.ScrollbarWidth && c.inBar.Scrolls() && x >= c.width-space.Rail && x < c.width && y >= c.top && y < c.top+c.shown
}

// Hover updates input scrollbar hover state at (x, y), returning true if the highlight changed.
func (c *Composer) Hover(x, y int) bool {
	return c.inGrip.Hover(c.inputBar(), y-c.top, x >= 0 && c.search == nil && c.onInputBar(x, y))
}

// inputBar returns the input scrollbar updated with the current scroll offset and hover target.
func (c *Composer) inputBar() Scrollbar {
	b := c.inGrip.On(c.inBar)
	b.Offset = min(max(c.scroll, 0), max(b.Total-b.Visible, 0))
	return b
}

// Wheel scrolls the input rows by step when overflowing, leaving the caret in place.
func (c *Composer) Wheel(x, y, step int) bool {
	if !c.inBar.Scrolls() || !c.Holds(x, y) {
		return false
	}
	c.scrollInput(c.scroll + step)
	return true
}

// cell maps a rendered (x, y) coordinate to the textarea grapheme origin, walking grapheme clusters per row.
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

// Press begins text selection at (x, y) or handles input scrollbar cap/track presses.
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

// Drag updates a grabbed input scrollbar thumb or extends the active text selection.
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

// Release ends a scrollbar thumb drag or finishes text selection (entering vi visual mode when dragging outside insert mode).
func (c *Composer) Release() {
	c.inGrip.Release()
	c.popGrip.Release()
	if c.selecting {
		c.selecting = false
		c.ta.EndSelection()
		c.viPointed()
	}
}

// SelectAll selects the entire prompt.
func (c *Composer) SelectAll() { c.ta.SelectAll() }

// CopySelection returns the selected text, or false if nothing is selected.
func (c *Composer) CopySelection() (tea.Cmd, bool) {
	if !c.ta.HasSelection() {
		return nil, false
	}
	text := c.ta.SelectedText()
	n := strings.Count(text, "\n") + 1
	return tea.Batch(clip.Copy(text), wm.Notify(lang.N(n, "Copied %d line.", "Copied %d lines.", n), wm.Success)), true
}

// Offset returns the cursor position as a rune offset from the start of the prompt.
func (c *Composer) Offset() int { return c.snap().cursor }

// AtTop reports whether moving up leaves the prompt (empty, or on the first line with no selection).
func (c *Composer) AtTop() bool {
	return c.ta.Value() == "" || (!c.ta.HasSelection() && c.ta.Line() == 0 && c.ta.LineInfo().RowOffset == 0)
}

// AtBottom reports whether moving down leaves the prompt (empty, or on the last line with no selection).
func (c *Composer) AtBottom() bool {
	info := c.ta.LineInfo()
	return c.ta.Value() == "" || (!c.ta.HasSelection() && c.ta.Line() == c.ta.LineCount()-1 && info.RowOffset >= info.Height-1)
}

// ClearSelection clears any active selection without modifying text.
func (c *Composer) ClearSelection() { c.ta.ClearSelection() }

// BackToDraft returns from a recalled history entry to the unsent draft, preserving edits on the recalled entry.
func (c *Composer) BackToDraft() {
	if c.recalling() {
		c.recall(len(c.ring) - c.cursor)
	}
}

// Recalling reports whether the prompt is currently showing a history entry instead of the draft.
func (c *Composer) recalling() bool { return c.ring != nil && c.cursor < len(c.ring) }

// RecallPos returns the 1-based history position and total count, or false when at the draft.
func (c *Composer) Recalling() (int, bool) { return c.cursor, c.recalling() }

// Kept returns off-screen draft and edited history entry texts whose paste chips must stay preserved.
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

// leaveRing clears the history ring and edits and restores the draft.
func (c *Composer) leaveRing() {
	c.ring, c.edits, c.draft, c.cursor, c.draftFiles = nil, nil, "", 0, nil
}

// Attached returns files attached to the next message.
func (c *Composer) Attachments() []string {
	out := make([]string, 0, len(c.attachments))
	for _, a := range c.attachments {
		out = append(out, a.Path)
	}
	return out
}

// live returns offers for the exact current prompt text, or nil if newer text has superseded them.
func (c *Composer) live() *completion {
	if c.comp != nil && c.comp.value != c.ta.Value() {
		return nil
	}
	return c.comp
}

// completingCommand reports whether a slash command name is still being typed so Enter accepts it.
func (c *Composer) namingCommand() bool {
	v := c.ta.Value()
	return strings.HasPrefix(v, "/") && !strings.ContainsAny(v, " \n")
}

// Offers returns the completion candidates currently shown in the popup, or nil if closed.
func (c *Composer) Completions() []string {
	if c.live() == nil {
		return nil
	}
	return append([]string(nil), c.comp.items...)
}

// CompletionOpen reports whether an actionable completion popup is open for the current text.
func (c *Composer) Completing() bool {
	comp := c.live()
	return comp != nil && !comp.info
}

// Offer updates the completion popup for text, ignoring stale responses or opening in vi normal mode.
// Re-offering the same text preserves the previous selection when possible.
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

// syncCompletion filters existing offers to match additional characters or closes stale completions.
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

// subsequence reports whether all runes of word appear in text in order.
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

// SetMinRows sets the minimum prompt height in rows (e.g. 1 row on compact terminals).
func (c *Composer) SetMinRows(n int) {
	n = min(max(n, 1), maxInputRows)
	if c.minRows == n {
		return
	}
	c.minRows = n
	c.ta.MinHeight = n
}

// Height returns the total height at the last fitted width, including hint rows above the input
// and the clamped input rows. The floating popup does not affect layout height.
func (c *Composer) Height() int {
	c.rebound()
	return min(max(c.ta.Height(), c.minRows), maxInputRows) + c.above(len(c.noteRows(c.width)))
}

// above returns the hint row count directly above the input, or 0 without a hint.
func (c *Composer) above(notes int) int {
	return notes
}

// Empty reports whether the prompt text and attachments are empty.
func (c *Composer) Empty() bool {
	return strings.TrimSpace(c.ta.Value()) == "" && len(c.attachments) == 0
}

// Focus updates input focus state.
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

// HandleKey inserts pasted text and unbound typed runes, or dispatches them as vi commands outside insert mode.
func (c *Composer) Update(msg tea.Msg) tea.Cmd {
	c.rebound()
	cmd := c.update(msg)
	c.viHold()
	return cmd
}

// update processes Bubble Tea messages for Update.
func (c *Composer) update(msg tea.Msg) tea.Cmd {
	// Owner callbacks run when applying async results and may mutate card state.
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
			// Pastes into search are flattened to a single line; in replace mode they overwrite character-by-character.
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
		// Fold large pastes into a compact chip.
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
		// Handle terminal clipboard response for the search query paste key.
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

// Send submits the prompt immediately unless the line ends with a backslash continuation (or returns to vi insert mode).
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

// Action dispatches a keymap action for the prompt or popup, handling vi overrides and owner callbacks.
func (c *Composer) Action(id string) tea.Cmd {
	Stir()
	c.rebound()
	defer c.viHold()
	if c.search != nil {
		// Forward ending action and append any async command needed to restore the selected match.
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

// action executes a keymap action when no history search is active.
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
	// Right or line end with the cursor at the end of the text takes the suggestion shown after it.
	if suggestion := c.shownSuggestion(); suggestion != "" && (id == "text.right" || id == "text.line.end") {
		return c.Insert(suggestion)
	}
	// Paste and image label chips are navigated and deleted atomically as a single unit.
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

// paste reads the system clipboard asynchronously, inserting repeated text or attaching clipboard images.
// Optional callback runs with the prior prompt state once text insertion completes.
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
			// Fold long pastes into a chip replacing the inserted text.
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

// graphemeStops returns rune offsets marking grapheme boundaries within line, ending with len(line).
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

// cursorLine returns the current line runes and the cursor rune column within that line.
func (c *Composer) cursorLine() ([]rune, int) {
	lines := strings.Split(c.ta.Value(), "\n")
	line := []rune(lines[min(c.ta.Line(), len(lines)-1)])
	return line, min(c.ta.Column(), len(line))
}

// graphemeSteps returns how many rune steps cross the grapheme cluster adjacent to the cursor.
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

// snapCluster aligns the cursor back to the start of a grapheme cluster if vertical motion landed inside one.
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

// snap returns the current prompt text and cursor rune offset.
func (c *Composer) snap() composerSnap {
	lines := strings.Split(c.ta.Value(), "\n")
	row := min(c.ta.Line(), len(lines)-1)
	off := 0
	for _, line := range lines[:row] {
		off += utf8.RuneCountInString(line) + 1
	}
	return composerSnap{value: c.ta.Value(), cursor: off + min(c.ta.Column(), utf8.RuneCountInString(lines[row]))}
}

// restore restores the prompt to snap.
func (c *Composer) restore(s composerSnap) {
	c.ta.SetValue(s.value)
	c.place(s.cursor)
}

// place moves the cursor to rune offset pos without altering text or selection.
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

// tracked records a pre-edit snapshot on the undo trail, clears redo, and tracks vi insert/replace boundaries.
func (c *Composer) tracked(before composerSnap) {
	if c.ta.Value() == before.value {
		return
	}
	// An edit makes the suggestion stale; the owner sets the next one when its answer for the new text arrives.
	c.suggested = ""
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
	// Keep an expanded paste synchronized across edits.
	c.followUnfolded()
}

// keptSnaps trims an undo/redo trail to the configured snapshot and byte limits, clearing dropped slices.
func keptSnaps(trail []composerSnap) []composerSnap {
	from, size := len(trail)-1, len(trail[len(trail)-1].value)
	for from > 0 && len(trail)-from < undoLimit && size+len(trail[from-1].value) <= undoBytes {
		from--
		size += len(trail[from].value)
	}
	clear(trail[:from])
	return trail[from:]
}

// forget resets undo/redo trails, unfolded paste state, and any active vi insert/replace tracking.
func (c *Composer) forget() {
	c.undo, c.redo, c.unfolded = nil, nil, nil
	c.vi.marked, c.vi.typing.ok = false, false
}

// stepUndo moves backward or forward one undo step, transferring the previous state to the opposite trail.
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

// splitBackslashLine replaces a trailing backslash before the cursor with a newline.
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

// ephemeral reports whether the bound session avoids writing drafts and history to disk.
func (c *Composer) ghost() bool { return c.Volatile != nil && c.Volatile() }

// entry constructs a history Entry for text with chip spans, attachments, session ID, and working directory.
func (c *Composer) entry(text string, files []attachment) Entry {
	return Entry{Text: text, Chips: c.chipsOf(text, files), Session: c.SessionID, Cwd: c.base(), At: time.Now().UnixMilli()}
}

// persist writes the bound session's draft to disk when text or attachments change (skipping recalled history slots).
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

// drafts serializes background draft disk writes so the latest draft always wins regardless of write ordering.
type drafts struct {
	mu sync.Mutex
	// pending maps file paths to queued draft payloads (nil removes the file).
	pending map[string][]byte
	write   sync.Mutex
}

// writeDraft queues an async disk write or removal for path (nil deletes), returning only error notices.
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

// saveHistory appends a sent prompt and its attachments to shared history unless the session is ephemeral.
func (c *Composer) remember(text string, files []attachment) {
	if c.ghost() || c.History == nil {
		return
	}
	c.History.Add(c.entry(text, files))
}

// recall navigates the history ring by delta d, loading history from the store on leaving the draft and restoring entry/draft attachments.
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

// keepSlot saves the active text and attachments into the current ring slot (draft or edited entry).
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

// slotText returns the saved text for ring slot i, or the draft text when past the newest entry.
func (c *Composer) slotText(i int) string {
	if i >= len(c.ring) {
		return c.draft
	}
	if e, ok := c.edits[i]; ok {
		return e
	}
	return c.ring[i].Text
}

// submit dispatches the current prompt as a command or message and clears the input state.
func (c *Composer) submit() tea.Cmd {
	if c.Sending != nil {
		c.Sending()
	}
	text := strings.TrimSpace(c.ta.Value())
	if text == "" && len(c.attachments) == 0 {
		return nil
	}
	// Messages take and record prompt attachments; commands leave attachments in the prompt.
	message := c.Literal || !strings.HasPrefix(text, "/")
	var attached []attachment
	if message {
		attached, c.attachments = c.attachments, nil
	}
	c.remember(text, attached)
	// Expand folded paste chips for submission and clear folded state afterward.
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
	// Pop the latest stashed draft back into the prompt when configured, after processing message attachments.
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

// sendFiles reads any unread recalled attachment files asynchronously before dispatching the message, notifying on read errors.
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

// without emits error notices for unreadable attachments before sending the remaining message.
func without(notes []string, sent tea.Cmd) tea.Cmd {
	switch len(notes) {
	case 0:
		return sent
	case 1:
		return tea.Batch(wm.Notify(notes[0]+" "+lang.T("Sent the message without this attachment."), wm.Warn), sent)
	}
	return tea.Batch(wm.Notify(strings.Join(notes, " ")+" "+lang.T("Sent the message without these attachments."), wm.Warn), sent)
}

var imageTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".bmp":  "image/png",
	".tif":  "image/png",
	".tiff": "image/png",
}

// attachPath loads an image file asynchronously and attaches it to the next message.
func (c *Composer) attach(path string) tea.Cmd {
	path = strings.TrimSpace(path)
	if path == "" {
		return wm.Notify(lang.T("Enter a file path."), wm.Warn)
	}
	path = fsx.ExpandHome(path)
	if _, ok := imageTypes[strings.ToLower(filepath.Ext(filepath.Clean(path)))]; !ok {
		return wm.Notify(lang.T("Choose a PNG, JPEG, GIF, WebP, BMP or TIFF image."), wm.Warn)
	}
	c.readSeq++
	id := c.readSeq
	base, name, session := c.base(), filepath.Base(path), c.SessionID
	c.reading = append(c.reading, pendingRead{id: id, name: name})
	return func() tea.Msg {
		if !filepath.IsAbs(path) {
			// Fall back to os.Getwd on the background goroutine if the app provided no base directory.
			dir := base
			if dir == "" {
				dir, _ = os.Getwd()
			}
			path = filepath.Join(dir, path)
		}
		att, err := readImage(path)
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if c.SessionID != session {
				if list := c.awayReading[session]; len(list) > 0 {
					list = slices.DeleteFunc(list, func(p pendingRead) bool { return p.id == id })
					if len(list) == 0 {
						delete(c.awayReading, session)
					} else {
						c.awayReading[session] = list
					}
				}
				if err == nil {
					if c.away == nil {
						c.away = map[string][]attachment{}
					}
					c.away[session] = append(c.away[session], attachment{Path: att.Path, Media: att.MediaType, Data: att.Data})
					return nil
				}
			} else {
				c.reading = slices.DeleteFunc(c.reading, func(p pendingRead) bool { return p.id == id })
			}
			switch {
			case errors.Is(err, fs.ErrNotExist) || errors.Is(err, filedrop.ErrMissing):
				return wm.Notify(lang.T("File not found: %s.", path), wm.Error)
			case errors.Is(err, fs.ErrPermission) || errors.Is(err, filedrop.ErrDenied):
				return wm.Notify(lang.T("Permission denied: %s.", path), wm.Error)
			case err != nil:
				return wm.Notify(lang.T("%s was not attached. %s", filepath.Base(path), lang.Error(err)), wm.Error)
			}
			c.attachments = append(c.attachments, attachment{Path: att.Path, Media: att.MediaType, Data: att.Data})
			return tea.Batch(c.persist(), wm.Notify(lang.T("Attached %s, %s.", filepath.Base(path), lang.Window().Size(float64(len(att.Data)))),
				wm.Success))
		}}
	}
}

// Attach loads and attaches the image file at path.
func (c *Composer) Attach(path string) tea.Cmd { return c.attach(path) }

// base returns the base directory for resolving relative attachment paths, or empty to fall back to os.Getwd off the UI loop.
func (c *Composer) base() string {
	if c.baseDir != nil {
		return c.baseDir()
	}
	return ""
}

// buttonLabel renders a fixed 3-cell send/steer/stop/offline button matching the current session state.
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

// sendLabel returns the rendered send button and its width, reusing the cached frame when buttonKey is unchanged.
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

// emptyLine renders the single-row empty prompt with only its focus-styled prompt marker.
func (c *Composer) emptyLine(w int) string {
	t := c.theme
	prompt := t.TextDim
	if c.focused {
		prompt = t.Accent
	}
	return render.Fit(lipgloss.NewStyle().Foreground(prompt).Render(c.ta.Prompt), w)
}

// noted reports whether any status state requires the hint line above the input (vi mode, custom hint, or stash).
func (c *Composer) noted() bool { return c.vi.on || c.Hint != "" || c.stash.Len() > 0 }

// noteText builds the text for the hint line above the input, prefixing vi mode/pending command when active.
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

// noteRows wraps and caches the hint line above the input at width w, aligning to space.Lead unless too narrow.
func (c *Composer) noteRows(w int) []string {
	if !c.noted() {
		return nil
	}
	text := c.noteText()
	if n := &c.note; n.ok && n.text == text && n.w == w && n.themed == c.themed {
		return n.rows
	}
	// Align at column 0 if the viewport is too narrow to fit a text column past space.Lead.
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
	// Highlight the active vi mode label.
	if c.vi.on {
		if word := c.vi.word(); strings.HasPrefix(parts[0], word) {
			rows[0] = lead + lipgloss.NewStyle().Foreground(c.theme.Accent).Bold(true).Render(word) +
				render.Dim(strings.TrimPrefix(parts[0], word), c.theme)
		}
	}
	c.note = noteShot{ok: true, text: text, w: w, themed: c.themed, rows: rows}
	return rows
}

// Fit wraps the input alongside the send button for width w so Height reports the exact line count.
func (c *Composer) Fit(w int) int {
	_, bw := c.sendLabel()
	return c.fit(w, bw)
}

// fit wraps the input for width w beside a send button of bw cells, omitting the button when width is insufficient.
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

// inputKey returns the current rendering cache key for the input rows.
func (c *Composer) inputKey(w, h, iw int) inputKey {
	key := inputKey{w: w, h: h, iw: iw, value: c.ta.Value(), line: c.ta.Line(), col: c.ta.Column(), scroll: c.scroll,
		height: c.ta.Height(), focused: c.ta.Focused(), hint: c.Hint, themed: c.themed, suggested: c.shownSuggestion()}
	key.from, key.to, key.selected = c.ta.Selection()
	if s := c.search; s != nil {
		key.search, key.label, key.query, key.caret = true, c.searchLabel(), s.query.Value(), s.query.Cursor()
	}
	return key
}

// View renders the composer within height h (hint line above an input/button row and optional scrollbar),
// skipping input redraws when only the send button pulses.
func (c *Composer) View(w, h int) string {
	c.rebound()
	rows := max(h, 1)
	button, bw := c.sendLabel()
	iw := c.fit(w, bw)
	// Hint rows sit directly above the input; preserve at least one row for the input.
	notes := c.noteRows(w)
	top := min(c.above(len(notes)), rows-1)
	c.top, c.shown, c.button.y = top, rows-top, top
	c.reveal(rows - top)
	key := c.inputKey(w, h-top, iw)
	if !c.drawn.ok || c.drawn.key != key {
		c.drawn = inputShot{ok: true, key: key}
		c.drawn.rows, c.drawn.total = c.input(rows-top, iw)
		c.drawn.cut = c.cut
		// Reuse the cached cursor position matching the current input drawing key.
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

// reveal scrolls the input to keep the caret visible after text/caret/viewport changes while allowing free scrolling otherwise.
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

// scrollInput sets the input scroll offset clamped to valid bounds.
func (c *Composer) scrollInput(top int) {
	c.scroll = min(max(top, 0), max(c.ta.Height()-c.shown, 0))
}

// input returns the visible wrapped rows fitted to iw, starting at scroll offset within rows max, and the hidden top row count.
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
	if c.ta.Value() != "" {
		c.suggest(input, iw)
	}
	for i := range input {
		input[i] = render.Fit(input[i], iw)
	}
	return input, total
}

// Click submits or stops/steers streaming when clicking the send button, returning true if handled.
func (c *Composer) Click(x, y int) (tea.Cmd, bool) {
	b := c.button
	if b.w == 0 || y != b.y || x < b.x || x >= b.x+b.w {
		return nil, false
	}
	if c.busy && c.Empty() && c.OnStop != nil {
		return c.OnStop(), true
	}
	// Return vi mode to insert after sending.
	c.viBack()
	return c.submit(), true
}

// Popup renders the active completion or stash popup overlay within at most h rows above the composer.
func (c *Composer) Popup(w, h int) []string {
	c.popItems, c.popBar = nil, panelBar{}
	// Omit the popup if width cannot fit one text column plus padding.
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
	// Redraw only when offers, selection, size, theme, scroll offset, or pointer state change.
	if p := &c.popped; !p.ok || p.comp != comp || p.idx != comp.idx || p.w != w || p.h != h || p.themed != c.themed || p.top != c.popTop ||
		p.grip != c.popGrip {
		rows, items, bar := c.popup(comp, w, h)
		c.popped = popupShot{ok: true, comp: comp, idx: comp.idx, w: w, h: h, themed: c.themed, top: c.popTop, grip: c.popGrip, rows: rows,
			items: items, bar: bar}
	}
	c.popItems, c.popBar = c.popped.items, c.popped.bar
	return slices.Clone(c.popped.rows)
}

// PopupClick handles clicks on popup rows (accepting candidates, restoring stashed drafts, or paging/grabbing the scrollbar).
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

// barClick handles scrollbar clicks for the completion and stash popups (cap paging or track jump/thumb grab).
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

// popupBar returns the scrollbar beside the cached popup lines with current scroll and hover state.
func (c *Composer) popupBar() Scrollbar {
	b := c.popGrip.On(c.popBar.bar)
	at := c.popTop
	if c.stash.Opened() {
		at = c.stashTop
	}
	b.Offset = min(max(at, 0), max(b.Total-b.Visible, 0))
	return b
}

// popupTo scrolls the completion popup to line top and snaps the highlight onto a visible candidate if scrolled off screen.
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

// PopupHeld reports whether a popup scrollbar thumb drag is in progress.
func (c *Composer) PopupHeld() bool { return c.popGrip.Holding() }

// PopupDrag moves a grabbed popup scrollbar thumb to row and releases it when pressed is false.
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

// PopupHover updates popup scrollbar hover highlighting at (x, row), returning true if the highlight changed.
func (c *Composer) PopupHover(x, row int) bool {
	b := c.popBar
	on := b.shown && row >= 0 && x >= b.x && row >= b.first && row < b.first+b.bar.Height
	return c.popGrip.Hover(c.popupBar(), row-b.first, on)
}

// PopupWheel scrolls the stash panel or moves the completion selection by step, consuming the event whenever a popup is visible.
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

// panelLine represents a body row in a surface panel with its styled text, plain text, item index, and highlight flag.
type panelLine struct {
	text, plain string
	item        int
	lit         bool
}

// panelBar caches geometry, scrollbar state, and per-line item mapping for a surface panel.
type panelBar struct {
	shown    bool
	x, first int
	bar      Scrollbar
	lines    []int
}

// panel lays out a padded surface panel of width w and up to height h with head/foot rows, scrollable body, and scrollbar.
func (c *Composer) panel(head []string, body []panelLine, foot []string, w, h, most, top int) ([]string, []int, int, panelBar) {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	lit := lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	edges := space.Gap + 2*space.InsetY
	rows := min(len(body), max(most, 1), max(h-edges-len(head)-len(foot), 1))
	top = min(max(top, 0), max(len(body)-rows, 0))
	// Keep lines and highlight inside the text area while leaving scrollbar rail columns clear.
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

// popup lays out completion candidate rows within width w and max height h, mapping each row to its item index
// and placing descriptions inline or in a fixed-height footer for the selected candidate.
func (c *Composer) popup(comp *completion, w, h int) ([]string, []int, panelBar) {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	dim := lipgloss.NewStyle().Foreground(t.TextDim).Background(t.Surface)
	lead, text := panelText(w)
	room := max(text-len(lead), 1)
	// Size the name column to the widest name so alignment stays stable while scrolling.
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
	// Add group headings before each group's first candidate when multiple groups exist.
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
		// Reserve height for the longest description so the popup height stays fixed as selection changes.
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
	// Keep the selected candidate (and its leading group heading) scrolled into view when candidates or selection change.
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

// panelText returns left padding (space.Lead) and rightmost text column within a surface panel, omitting rail columns
// and falling back to column 0 when too narrow.
func panelText(w int) (string, int) {
	text := min(paneLine(w), w-1)
	if text <= space.Lead {
		return "", max(text, 1)
	}
	return strings.Repeat(" ", space.Lead), text
}

// panelled wraps panel content with vertical inset surface rows and a leading gap row separating it from underlying rows.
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

// OverlayPopup composites the completion/stash popup over the rows directly above the composer without shifting layout.
func OverlayPopup(above []string, popup []string) []string {
	if len(popup) == 0 || len(above) == 0 {
		return above
	}
	popup = popup[max(len(popup)-len(above), 0):]
	copy(above[len(above)-len(popup):], popup)
	return above
}

// Cursor returns the active terminal cursor inside the input or on the vi search line,
// using block, underline, or bar shapes when vi mode is enabled.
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
	// Hide the cursor when the caret row is scrolled out of view.
	if cur.Y < c.top || cur.Y >= c.top+c.shown {
		return nil
	}
	cur.Shape = c.viShape(cur.Shape)
	return cur
}

// StatusSummary formats a concise summary of attached files, total size, and history recall position.
func (c *Composer) Status() string {
	var parts []string
	said := lang.Window()
	// Treat recalled files as loading until their bytes are read.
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
	// attachmentChips formats attached image labels appended on message submission.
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

// trailingBackslash reports whether a backslash immediately precedes the cursor.
func (c *Composer) escaped() bool {
	lines := strings.Split(c.ta.Value(), "\n")
	row := min(c.ta.Line(), len(lines)-1)
	runes := []rune(lines[row])
	col := min(c.ta.Column(), len(runes))
	return col > 0 && runes[col-1] == '\\'
}

// historySearch tracks active readline-style reverse history search state and the prior draft for cancellation.
type historySearch struct {
	query *field.Field
	// at is the ring index of the matching entry, or len(ring) when unmatched.
	at          int
	saved       string
	savedCursor int
	// mine restricts search matches to the bound session.
	mine bool
	// Lazily lowercased entry strings cached across query edits and frame redraws.
	folded []string
	known  []bool
}

// lower returns the cached lowercase string for ring entry i.
func (s *historySearch) fold(i int, text string) string {
	if i >= len(s.known) {
		return strings.ToLower(text)
	}
	if !s.known[i] {
		s.folded[i], s.known[i] = strings.ToLower(text), true
	}
	return s.folded[i]
}

// startSearch starts a reverse history search starting from the current prompt across all sessions.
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

// searching reports whether a reverse history search is active.
func (c *Composer) Searching() bool { return c.search != nil }

// ViContext returns the priority keymap context for vi mode (keys.ViInsert, keys.ViNormal, or empty when inactive or overlaid).
func (c *Composer) ViContext() string {
	if !c.keys.Vi() || c.stash.Opened() || c.Completing() || c.search != nil {
		return ""
	}
	if v := &c.vi; v.on && v.mode == viNormal && !v.pending() {
		return keys.ViNormal
	}
	return keys.ViInsert
}

// matches reports whether ring entry i matches the search query and optional session filter.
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

// searchFrom steps backward from index i to find the nearest matching entry, preserving the current match if none precedes it.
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

// searchTyped appends query text and searches from the current match or newest entry.
func (c *Composer) searchTyped(msg tea.Msg) {
	if !c.search.query.Take(msg) {
		return
	}
	c.searchFrom(min(c.search.at, len(c.ring)-1))
	if !c.matches(c.search.at) {
		c.searchFrom(len(c.ring) - 1)
	}
}

// searchAction handles keymap actions during history search (step older, toggle session scope, edit query, cancel, or accept).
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

// keepMatch exits search mode and restores the matched history entry (or the draft if unmatched), loading its files asynchronously.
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

// searchHead returns the search marker and label prefix within width w, omitting the label if space is too tight.
func (c *Composer) searchHead(w int) string {
	glyph := c.theme.Glyphs.Search
	accent := lipgloss.NewStyle().Foreground(c.theme.Accent)
	head := accent.Render(glyph) + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(glyph), 1))
	if label := c.searchLabel() + " "; ansi.StringWidth(head)+ansi.StringWidth(label)+textLeast <= w {
		head += accent.Render(label)
	}
	return head
}

// searchLabelWidth returns the width of the search prefix before the query at width w.
func (c *Composer) searchLabelWidth(w int) int {
	return ansi.StringWidth(c.searchHead(w))
}

// searchLabel formats the search scope label and match/miss status.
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

// searchLine formats the full search bar line (prefix + query) for display.
func (c *Composer) searchLine(w int) string {
	query, _ := c.search.query.Line(max(w-c.searchLabelWidth(w), 1))
	return render.Fit(c.searchHead(w)+query, w)
}
