package cards

import (
	"cmp"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for a form: every row, typed rows, and choice rows
const (
	FormContext     = "form"
	FormTextContext = "form.text"
	FormPickContext = "form.pick"
)

// registerFormKeys registers the form and hub keys.
func registerFormKeys(km *keys.Map) {
	for name, doc := range map[string]string{FormContext: "forms", FormTextContext: "form text fields", FormPickContext: "form choice fields"} {
		if keys.ContextDoc(name) == "" {
			if err := keys.AddContext(name, doc); err != nil {
				panic(err)
			}
		}
	}
	for _, a := range []keys.Action{
		{ID: "form.next", Context: FormContext, Label: "next", Doc: "Move to the next field", Default: []string{"down", "tab"}, Quiet: true},
		{ID: "form.prev", Context: FormContext, Label: "previous", Doc: "Move to the previous field", Default: []string{"up", "shift+tab"}, Quiet: true},
		{ID: "form.submit", Context: FormContext, Label: "submit", Doc: "Submit the form", Default: []string{"ctrl+s"}},
		{ID: "form.cancel", Context: FormContext, Label: "cancel", Doc: "Close the form without saving", Default: []string{"esc"}},
		{ID: "form.empty", Context: FormContext, Label: "empty", Doc: "Empty the selected field", Default: []string{"ctrl+l"}},
		{ID: "form.enter", Context: FormTextContext, Label: "next", Doc: "Go to the next field, or submit from the last one", Default: []string{"enter"}},
		{ID: "form.complete", Context: FormTextContext, Label: "complete", Doc: "Complete the path typed into the field", Default: []string{"tab"},
			Quiet: true},
		{ID: "form.toggle", Context: FormPickContext, Label: "change", Doc: "Toggle, choose or press the selected field", Default: []string{"enter", "space"}},
		{ID: "form.choice.next", Context: FormPickContext, Label: "next choice", Doc: "Move to the next choice", Default: []string{"right"}, Quiet: true},
		{ID: "form.choice.prev", Context: FormPickContext, Label: "previous choice", Doc: "Move to the previous choice", Default: []string{"left"}, Quiet: true},
	} {
		km.Register(a)
	}
}

// FieldKind specifies the value type of a form field.
type FieldKind int

const (
	// Single-line text input
	FieldText FieldKind = iota
	// Masked password or secret input
	FieldSecret
	// Integer or decimal number input
	FieldNumber
	// Boolean toggle
	FieldBool
	// Selection from a list of choices
	FieldChoice
	// Read-only text row
	FieldNote
	// Action button row
	FieldButton
	// FieldList opens a list editor overlay for selecting known items or entering custom ones.
	// Its value is encoded by ItemsValue and decoded by ItemsOf.
	FieldList
)

// Choice represents a field option with its underlying value and display label.
type Choice struct {
	Value   string
	Label   string
	Meaning string
}

// Field defines a single form field. Display strings (label, help, unit, add label, choice labels, and Says output)
// are rendered as plain text with escape sequences stripped.
type Field struct {
	ID    string
	Label string
	// Help describes what to enter and appears in the help pane while focused, above any selected choice help.
	Help string
	Kind FieldKind
	// Value is the field text, selected choice value, or boolean state.
	Value    string
	Choices  []Choice
	Required bool
	// Unset allows clearing a choice field back to an empty value.
	Unset bool
	// Unit is a dim suffix shown after a numeric or duration field.
	Unit string
	// More hides the field under the "more options" row until expanded.
	More bool
	// Picked forces the caller picker regardless of choice count (e.g. for multi-select pickers).
	Picked bool
	// Says formats a choice value that does not match any Choice entry; if nil, the raw value is shown.
	Says func(value string) string
	// Select highlights the initial text so the first typed character replaces it, while cursor keys preserve it.
	Select bool
	// Check validates a value and returns an error message or empty string. Errors appear inline when space permits,
	// or highlight the value and raise an error toast. List fields also run Check on each typed item.
	Check func(value string) string
	// Ordered enables reordering items in a list field.
	// Adding sets the prompt text on the list add row, such as "Add a skill".
	Ordered bool
	Adding  string
	// Path enables Tab path completion for this field. For PATH-separated strings, Tab completes the last segment.
	Path PathKind
	// Base is the working directory used to resolve relative paths during completion; empty defaults to the process directory.
	Base string
	// Served marks a path resolved on the server host (such as schedule output directories).
	// When connected to a remote server (Env.Elsewhere), Tab completion is disabled and help notes that paths live on the server.
	Served bool
}

// servedElsewhere is appended to Served path field help when connected to a remote server.
const servedElsewhere = "Paths are resolved on the server host, where ~ is the server user's home directory."

// FormSpec configures a form's fields, submission handler, and custom actions.
type FormSpec struct {
	Title string
	// Intro provides static header lines above the fields (such as usage text) that remain fixed while the form is open.
	// Lines preserve theme colors while stripping other control sequences; callers must sanitize untrusted text explicitly.
	Intro  []string
	Fields []Field
	// Submit is the submit button label.
	Submit string
	// Done receives field values by ID once all fields pass validation.
	Done func(f *Form, values map[string]string) tea.Cmd
	// Cancel runs on cancel; if nil, the form does not close automatically.
	Cancel func(f *Form) tea.Cmd
	// Closed runs after the form is removed from the hub to clean up pending callbacks.
	Closed func(f *Form) tea.Cmd
	// Pick opens a caller-provided picker for long choice lists; if nil, choices cycle inline.
	Pick func(f *Form, field Field) tea.Cmd
	// Changed runs when a field commits a value (switch toggle, choice change, or text field blur).
	Changed func(f *Form, field Field) tea.Cmd
	// Press runs when a button field is activated.
	Press func(f *Form, field Field) tea.Cmd
	// Item returns a prompt handler for adding items to a list field; nil falls back to text entry.
	Item func(f *Form, field Field) func(heading, was string, done func(item string) tea.Cmd) tea.Cmd
	// Context is the keymap context for form-specific actions, and Actions maps action IDs to handlers.
	Context string
	Actions map[string]func(f *Form) tea.Cmd
	// Hints defines button labels for form-specific actions.
	Hints []wm.Hint
}

// formRow identifies a rendered row: a field, the "more options" toggle, or the submit button.
type formRow struct {
	field  int
	more   bool
	submit bool
}

// Form is a card for editing, validating, and submitting structured fields.
type Form struct {
	env    *Env
	spec   FormSpec
	fields []Field
	// edits stores a line editor per text field (nil for non-text fields).
	edits []*field.Field
	// kept caches the last text committed via Changed for each field.
	kept  map[string]string
	focus int
	more  bool
	busy  bool
	errs  map[string]string
	// told tracks field IDs whose inline validation error overflowed and already triggered a toast.
	told map[string]string
	top  int
	// w is the width at the last paint, and h is the height of the field area above the help pane.
	w, h int
	// cx and cy store the last cursor position (cx < 0 when hidden).
	cx, cy int
	// found stores the active Tab completion results for the focused path field until the text changes.
	found pathOffers
	// paths caches directory listings for completion. waiting tracks a pending directory read
	// (start time since and last spinner frame spun).
	paths   Folders
	waiting string
	since   time.Time
	spun    int
	// rev increments on content changes; laid and drawn cache the last layout and rendered frame.
	rev   uint64
	laid  formLayout
	drawn formShot
	// railed indicates whether lines overflowed the viewport beside a scrollbar of n lines;
	// grip tracks pointer state and side stores row rects beside the scrollbar.
	railed bool
	n      int
	grip   Grip
	side   render.Scrolled
	turns  *wheel.Wheel
	reveal bool
	// pane renders the focused field help below the fields with an independent scrollbar.
	// placed tracks field changes; need caches the maximum help line count for a given width and field count.
	pane   detailPane
	placed uint64
	need   formNeed
	// introW and introN cache the wrapped intro line count at width introW.
	introW, introN int
	// status caches the help pane status row count at the last measured width.
	status formStatus
}

// pathOffers stores Tab completion candidates for a path field: the candidate names,
// the base prefix before the completed segment, the original field text before completion,
// and the active candidate index (-1 initially). Subsequent Tab presses cycle through offers.
type pathOffers struct {
	shown  bool
	names  []string
	texts  []string
	before string
	typed  string
	at     int
}

// line formats completion offers onto a single line within tw columns, starting from the active offer
// and appending the position or total count; offers that do not fit completely are omitted.
func (o pathOffers) line(tw int) string {
	if len(o.names) == 0 {
		return lang.T("Nothing matches.")
	}
	count := foundCount(len(o.names), lang.Window().Number(len(o.names)))
	from := 0
	if o.at >= 0 {
		count, from = lang.Window().Number(o.at+1)+"/"+lang.Window().Number(len(o.names)), o.at
	}
	text, used := "", ansi.StringWidth(count)
	for _, name := range o.names[from:] {
		w := ansi.StringWidth(name) + 2
		if used+w > tw {
			break
		}
		text, used = text+name+"  ", used+w
	}
	return text + count
}

// formNeed caches the maximum wrapped help height for a width and field count.
type formNeed struct {
	ok     bool
	w      int
	placed uint64
	n      int
}

// formKey identifies the cached state for a form layout.
type formKey struct {
	rev, news uint64
	w         int
	look      look
}

// formLayout stores a form's cached layout and any field IDs whose errors overflowed.
type formLayout struct {
	ok    bool
	key   formKey
	lines []formLine
	unfit []string
}

// formShot caches the last rendered form lines and status row for animation updates.
type formShot struct {
	ok     bool
	key    formKey
	h      int
	head   string
	status bool
	spin   int
	view   string
}

// key returns the current layout cache key.
func (f *Form) key(w int) formKey {
	return formKey{rev: f.rev, news: news.Load(), w: w, look: lookOf(f.env.Theme)}
}

// Card interface implementation
var _ interface {
	wm.Card
	wm.Contexter
	wm.Hinter
	wm.Cursorer
	wm.Answerer
	wm.Grabber
	wm.Hoverer
	wm.Animator
	wm.Waker
	Closer
} = (*Form)(nil)

// formReading is the help pane status text while waiting on a directory read.
const formReading = "Reading the folder..."

// reading reports whether a directory read is pending for the focused field.
func (f *Form) reading() bool {
	fd := f.field()
	return f.waiting != "" && fd != nil && f.waiting == fd.ID+"\x00"+fd.Value
}

// Animate advances the loading spinner during a pending directory read and repaints only the status row.
func (f *Form) Animate(float64) bool {
	if !f.reading() {
		return false
	}
	frame := SpinFrame(f.since)
	if frame == f.spun {
		return false
	}
	f.spun = frame
	return true
}

// Awake keeps animation frames running during a pending directory read.
func (f *Form) Awake() bool { return f.reading() }

// Closed invokes Spec.Closed when the form is removed from the hub.
func (f *Form) Closed() tea.Cmd {
	if f.spec.Closed != nil {
		return f.spec.Closed(f)
	}
	return nil
}

// pathLook limits how many directory entries Tab inspects to keep completion fast.
const pathLook = 400

// Answers reports whether the form handles the action (Tab completes in path fields, otherwise advances focus).
func (f *Form) Answers(id string) bool {
	if id != "form.complete" {
		return true
	}
	fd := f.field()
	return fd != nil && typed(fd.Kind) && f.completes(fd)
}

// completes reports whether Tab should complete local paths for fd (disabled for remote server paths).
func (f *Form) completes(fd *Field) bool {
	return fd.Path != PathNone && !(fd.Served && f.env != nil && f.env.Elsewhere)
}

// complete performs Tab path completion on the focused field, inserting a single match or common prefix,
// or cycling through matches in the help pane. Uncached directories are read asynchronously.
func (f *Form) complete() tea.Cmd {
	fd := f.field()
	if fd == nil || !f.completes(fd) {
		return nil
	}
	base := f.env.ProjectDir
	if f.env.WorkDir != nil {
		base = f.env.WorkDir()
	}
	if fd.Base != "" {
		base = fd.Base
	}
	// Pressing Tab immediately after showing multiple matches cycles to the next offer.
	if o := &f.found; o.shown && len(o.texts) > 1 && (fd.Value == o.typed || o.at >= 0 && fd.Value == o.before+o.texts[o.at]) {
		o.at = (o.at + 1) % len(o.texts)
		f.SetValue(fd.ID, o.before+o.texts[o.at])
		return nil
	}
	// For PATH-separated text, complete only the trailing segment and leave earlier segments intact.
	before, word := "", fd.Value
	offers, ready, read := f.paths.Offers(f, word, base, fd.Path, pathLook)
	if at := strings.LastIndexByte(word, os.PathListSeparator); ready && len(offers) == 0 && at >= 0 {
		var again tea.Cmd
		before, word = word[:at+1], word[at+1:]
		offers, ready, again = f.paths.Offers(f, word, base, fd.Path, pathLook)
		read = tea.Batch(read, again)
	}
	f.found = pathOffers{}
	if wait := fd.ID + "\x00" + fd.Value; !ready {
		// Preserve the current spinner frame when waiting on the same text.
		if f.waiting != wait {
			f.since, f.spun = time.Now(), 0
		}
		f.waiting = wait
		return read
	}
	f.waiting = ""
	switch len(offers) {
	case 0:
		f.found = pathOffers{shown: true}
		return read
	case 1:
		f.SetValue(fd.ID, before+offers[0].Text)
		return read
	}
	common := offers[0].Text
	for _, offer := range offers[1:] {
		// Trim complete runes only, never partial UTF-8 sequences.
		for !strings.HasPrefix(offer.Text, common) {
			_, size := utf8.DecodeLastRuneInString(common)
			common = common[:len(common)-size]
		}
	}
	if len(common) > len(word) {
		f.SetValue(fd.ID, before+common)
		return read
	}
	found := pathOffers{shown: true, before: before, typed: fd.Value, at: -1}
	for _, offer := range offers {
		found.names, found.texts = append(found.names, offer.Display), append(found.texts, offer.Text)
	}
	f.found = found
	return read
}

// NewForm constructs a Form from spec with the cursor on its first field.
// The title and submit label are sanitized to single-line plain text; intro lines retain styling.
func NewForm(env *Env, spec FormSpec) *Form {
	spec.Title, spec.Submit = named(spec.Title), named(spec.Submit)
	intro := make([]string, len(spec.Intro))
	for i, line := range spec.Intro {
		intro[i] = painted(line)
	}
	spec.Intro = intro
	f := &Form{env: env, spec: spec, errs: map[string]string{}, told: map[string]string{}, cx: -1, reveal: true}
	f.place(spec.Fields)
	f.focus = f.next(-1, 1)
	return f
}

// drawn strips escape sequences, control characters, bidirectional controls, and Unicode tag characters
// from untrusted display strings rendered in labels, help, choices, and validation errors.
func drawn(text string) string {
	return term.CleanText(text)
}

// named sanitizes text like drawn and collapses line breaks into spaces for single-line slots
// (titles, buttons, labels, units, choices, list items, and validation errors).
func named(text string) string {
	return strings.ReplaceAll(strings.Trim(drawn(text), "\n"), "\n", " ")
}

// colored matches a single SGR color or text style escape sequence, compiled on first use.
var colored = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\x1b\[[0-9;:]*m`) })

// painted preserves SGR color and style sequences while sanitizing all surrounding text with drawn.
func painted(line string) string {
	if !strings.ContainsRune(line, 0x1b) {
		return drawn(line)
	}
	var b strings.Builder
	at := 0
	for _, found := range colored().FindAllStringIndex(line, -1) {
		b.WriteString(drawn(line[at:found[0]]))
		b.WriteString(line[found[0]:found[1]])
		at = found[1]
	}
	b.WriteString(drawn(line[at:]))
	return b.String()
}

// place initializes fields and their line editors, sanitizing display text according to whether each slot is single-line or multi-line.
func (f *Form) place(fields []Field) {
	f.fields = slices.Clone(fields)
	f.edits = make([]*field.Field, len(f.fields))
	f.kept = map[string]string{}
	for i := range f.fields {
		fd := &f.fields[i]
		fd.Help, fd.Unit, fd.Adding = drawn(fd.Help), named(fd.Unit), named(fd.Adding)
		if fd.Served && fd.Path != PathNone && f.env != nil && f.env.Elsewhere && !strings.Contains(fd.Help, servedElsewhere) {
			fd.Help = strings.TrimSpace(fd.Help + " " + servedElsewhere)
		}
		if fd.Kind == FieldNote {
			fd.Label = drawn(fd.Label)
		} else {
			fd.Label = named(fd.Label)
		}
		if len(fd.Choices) > 0 {
			fd.Choices = slices.Clone(fd.Choices)
			for c := range fd.Choices {
				fd.Choices[c].Label, fd.Choices[c].Meaning = named(fd.Choices[c].Label), drawn(fd.Choices[c].Meaning)
			}
		}
		if says := fd.Says; says != nil {
			fd.Says = func(value string) string { return drawn(says(value)) }
		}
	}
	for i, fd := range f.fields {
		if typed(fd.Kind) {
			f.edits[i] = field.New(fd.Value)
			f.edits[i].Masked = fd.Kind == FieldSecret
			if fd.Select {
				f.edits[i].SelectAll()
			}
			f.kept[fd.ID] = fd.Value
		}
	}
	f.rev++
	f.placed++
}

// SetFields replaces the fields while preserving focus on the current field.
func (f *Form) SetFields(fields []Field) {
	at := ""
	if fd := f.field(); fd != nil {
		at = fd.ID
	}
	f.place(fields)
	for i, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].ID == at {
			f.focus = i
			return
		}
	}
	f.focus = f.next(min(f.focus, len(f.rows())-1)-1, 1)
}

// Commit sets a field's value and triggers Changed (used by external pickers).
func (f *Form) Commit(id, value string) tea.Cmd {
	f.SetValue(id, value)
	for _, fd := range f.fields {
		if fd.ID == id {
			return f.changed(fd)
		}
	}
	return nil
}

// changed invokes Spec.Changed if configured.
func (f *Form) changed(fd Field) tea.Cmd {
	if typed(fd.Kind) {
		f.kept[fd.ID] = fd.Value
	}
	if f.spec.Changed == nil {
		return nil
	}
	return f.spec.Changed(f, fd)
}

// leave invokes Changed for the focused field if its text changed since the last call.
func (f *Form) leave() tea.Cmd {
	if fd := f.field(); fd != nil && typed(fd.Kind) && f.kept[fd.ID] != fd.Value {
		return f.changed(*fd)
	}
	return nil
}

// moveTo moves focus to row i and commits any pending text edit on the previous field.
func (f *Form) moveTo(i int) tea.Cmd {
	if i == f.focus {
		f.reveal = true
		return nil
	}
	cmd := f.leave()
	f.focus, f.found, f.reveal = i, pathOffers{}, true
	return cmd
}

// edit returns the focused field's line editor, or nil if it is not a text field.
func (f *Form) edit() *field.Field {
	if r := f.row(); r.field >= 0 {
		return f.edits[r.field]
	}
	return nil
}

// sync copies the focused field's text from its editor.
func (f *Form) sync() {
	if r := f.row(); r.field >= 0 && f.edits[r.field] != nil {
		fd := &f.fields[r.field]
		if v := f.edits[r.field].Value(); v != fd.Value {
			fd.Value = v
			f.found = pathOffers{}
			delete(f.errs, fd.ID)
		}
	}
}

func (f *Form) Title() string { return f.spec.Title }
func (f *Form) Init() tea.Cmd { return nil }

// typedOnly reports whether all fields are text inputs, omitting the submit and more-options rows.
func (f *Form) typedOnly() bool {
	return len(f.fields) > 0 && !slices.ContainsFunc(f.fields, func(fd Field) bool { return !typed(fd.Kind) })
}

// rows returns visible rows in display order, excluding hidden "more" fields until expanded.
func (f *Form) rows() []formRow {
	var out []formRow
	if f.typedOnly() {
		for i := range f.fields {
			out = append(out, formRow{field: i})
		}
		return out
	}
	hidden := 0
	for i, fd := range f.fields {
		if fd.More && !f.more {
			hidden++
			continue
		}
		out = append(out, formRow{field: i})
	}
	if hidden > 0 || slices.ContainsFunc(f.fields, func(fd Field) bool { return fd.More }) {
		out = append(out, formRow{field: -1, more: true})
	}
	return append(out, formRow{field: -1, submit: true})
}

// focusable reports whether row i can receive focus (notes are read-only).
func (f *Form) focusable(r formRow) bool { return r.field < 0 || f.fields[r.field].Kind != FieldNote }

// next returns the next focusable row from i in direction d, or i if none exist.
func (f *Form) next(i, d int) int {
	rows := f.rows()
	for j := i + d; j >= 0 && j < len(rows); j += d {
		if f.focusable(rows[j]) {
			return j
		}
	}
	if i < 0 {
		return 0
	}
	return i
}

// row returns the focused row.
func (f *Form) row() formRow {
	rows := f.rows()
	f.focus = min(max(f.focus, 0), len(rows)-1)
	return rows[f.focus]
}

// field returns the focused field, or nil on the more-options or submit row.
func (f *Form) field() *Field {
	if r := f.row(); r.field >= 0 {
		return &f.fields[r.field]
	}
	return nil
}

// typed reports whether kind uses a text editor.
func typed(k FieldKind) bool { return k == FieldText || k == FieldSecret || k == FieldNumber }

// Contexts returns active keymap contexts: form context, help paging when overflowing, and row context.
func (f *Form) Contexts() []string {
	out := []string{}
	if f.spec.Context != "" {
		out = append(out, f.spec.Context)
	}
	if f.pane.overflows() {
		out = append(out, keys.Detail)
	}
	if fd := f.field(); fd != nil && typed(fd.Kind) {
		return append(out, FormTextContext, FormContext, keys.Text)
	}
	return append(out, FormPickContext, FormContext)
}

// last reports whether the focused row is the last focusable row.
func (f *Form) last() bool { return f.next(f.focus, 1) == f.focus }

// Hints returns active action hints for the focused row and form.
func (f *Form) Hints() []wm.Hint {
	send := f.spec.Submit
	if send == "" {
		send = lang.T("Done")
	}
	if f.typedOnly() {
		if f.last() {
			return []wm.Hint{{Action: "form.enter", Label: send}}
		}
		return []wm.Hint{{Action: "form.enter", Label: lang.T("next")}}
	}
	rows := f.rows()
	r := f.row()
	var hints []wm.Hint
	switch fd := f.field(); {
	case r.submit:
		hints = []wm.Hint{{Action: "form.toggle", Label: send}}
	case r.more:
		hints = []wm.Hint{{Action: "form.toggle", Label: lang.T("show")}, {Action: "form.submit", Label: send}}
	case fd != nil && typed(fd.Kind) && rows[f.next(f.focus, 1)].submit:
		hints = []wm.Hint{{Action: "form.enter", Label: send}}
	case fd != nil && typed(fd.Kind):
		hints = []wm.Hint{{Action: "form.enter", Label: lang.T("next")}, {Action: "form.submit", Label: send}}
	case fd != nil && fd.Kind == FieldButton:
		hints = []wm.Hint{{Action: "form.toggle", Label: fd.Label}, {Action: "form.submit", Label: send}}
	default:
		hints = []wm.Hint{{Action: "form.toggle", Label: lang.T("change")}, {Action: "form.submit", Label: send}}
	}
	// Non-text fields clear their value via button rather than text deletion.
	if fd := f.field(); fd != nil && (fd.Kind == FieldChoice || fd.Kind == FieldList) && emptiable(fd) {
		hints = append(hints, wm.Hint{Action: "form.empty"})
	}
	return append(hints, f.spec.Hints...)
}

// Value returns a field value by ID, or empty string if not found.
func (f *Form) Value(id string) string {
	for _, fd := range f.fields {
		if fd.ID == id {
			return fd.Value
		}
	}
	return ""
}

// SetValue updates a field value by ID.
func (f *Form) SetValue(id, value string) {
	f.rev++
	for i := range f.fields {
		if f.fields[i].ID == id {
			f.fields[i].Value = value
			if f.edits[i] != nil {
				f.edits[i].SetValue(value)
				f.kept[id] = value
			}
			delete(f.errs, id)
		}
	}
}

// SetError attaches a validation error to a field and moves focus to it.
// Errors appear inline if space allows, or highlight the value and emit a toast once per error.
func (f *Form) SetError(id, text string) {
	f.rev++
	f.errs[id] = named(text)
	delete(f.told, id)
	for i, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].ID == id {
			f.focus = i
			f.reveal = true
		}
	}
}

// SetBusy toggles submission blocking while an async submit is in flight.
func (f *Form) SetBusy(on bool) { f.busy = on }

// Values returns all field values keyed by ID.
func (f *Form) Values() map[string]string {
	out := make(map[string]string, len(f.fields))
	for _, fd := range f.fields {
		if fd.Kind != FieldNote && fd.Kind != FieldButton {
			out[fd.ID] = fd.Value
		}
	}
	return out
}

// submit validates all fields, focuses the first invalid field, and calls Spec.Done on success.
func (f *Form) submit() tea.Cmd {
	if f.busy {
		return nil
	}
	kept := f.leave()
	// Treat each submission's validation errors as fresh so overflowing errors toast again.
	f.errs, f.told = map[string]string{}, map[string]string{}
	first := ""
	for _, fd := range f.fields {
		problem := ""
		switch v := strings.TrimSpace(fd.Value); {
		case fd.Kind == FieldNote, fd.Kind == FieldButton:
		case fd.Required && v == "":
			problem = lang.T("required")
		case fd.Kind == FieldNumber && v != "":
			if _, err := strconv.ParseFloat(v, 64); err != nil {
				problem = lang.T("not a number")
			}
		}
		if problem == "" && fd.Check != nil && fd.Kind != FieldNote && fd.Kind != FieldButton && fd.Kind != FieldList {
			problem = fd.Check(fd.Value)
		}
		if problem != "" {
			f.errs[fd.ID] = named(problem)
			if first == "" {
				first = fd.ID
			}
		}
	}
	if first != "" {
		if !f.more {
			for _, fd := range f.fields {
				if fd.ID == first && fd.More {
					f.more = true
				}
			}
		}
		f.SetError(first, f.errs[first])
		return kept
	}
	if f.spec.Done == nil {
		return kept
	}
	return tea.Batch(kept, f.spec.Done(f, f.Values()))
}

// choiceAt returns the index of the choice matching the field's value, or -1 if missing.
func choiceAt(fd *Field) int {
	return slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == fd.Value })
}

// cycle advances a choice field by d steps with wrap-around.
func (f *Form) cycle(fd *Field, d int) {
	if len(fd.Choices) == 0 {
		return
	}
	i := choiceAt(fd)
	if i < 0 && d < 0 {
		i = 0
	}
	fd.Value = fd.Choices[(i+d+len(fd.Choices))%len(fd.Choices)].Value
	delete(f.errs, fd.ID)
}

// pickAbove is the maximum number of choices cycled inline before opening a picker.
const pickAbove = 8

// toggle activates the focused row (toggles booleans, cycles/picks choices, expands options, or submits).
func (f *Form) toggle() tea.Cmd {
	r := f.row()
	switch {
	case r.submit:
		return f.submit()
	case r.more:
		f.more = !f.more
		return nil
	}
	fd := &f.fields[r.field]
	switch fd.Kind {
	case FieldBool:
		fd.Value = strconv.FormatBool(fd.Value != "true")
		delete(f.errs, fd.ID)
		return f.changed(*fd)
	case FieldChoice:
		if (len(fd.Choices) > pickAbove || fd.Picked) && f.spec.Pick != nil {
			return f.spec.Pick(f, *fd)
		}
		f.cycle(fd, 1)
		return f.changed(*fd)
	case FieldButton:
		if f.spec.Press != nil {
			return f.spec.Press(f, *fd)
		}
	case FieldList:
		return f.openList(*fd)
	}
	return nil
}

// openList opens a list field editor overlay and applies edits immediately.
func (f *Form) openList(fd Field) tea.Cmd {
	id := fd.ID
	spec := ItemsSpec{Title: fd.Label, Glyph: f.env.Theme.Glyphs.Settings, Key: "form:" + f.spec.Title + ":" + id, Adding: fd.Adding,
		Ordered: fd.Ordered, Words: func(item string) string { return itemWords(fd, item) },
		Held: func() []string { return ItemsOf(f.Value(id)) },
		Store: func(items []string, _ ItemsChange, then func()) tea.Cmd {
			cmd := f.Commit(id, ItemsValue(items))
			if then != nil {
				then()
			}
			return cmd
		},
		Field: Field{Label: fd.Label, Help: fd.Help, Check: fd.Check, Path: fd.Path, Base: fd.Base, Served: fd.Served}}
	if fd.Help != "" {
		spec.Intro = func() []string { return []string{fd.Help} }
	}
	if len(fd.Choices) > 0 {
		choices := fd.Choices
		spec.Choices = func() []Choice { return choices }
	}
	if f.spec.Item != nil {
		spec.Ask = f.spec.Item(f, fd)
	}
	return stack(f, NewItems(f.env, spec))
}

// itemWords formats a list item as sanitized single-line text using Choice label, Says, or the raw item.
func itemWords(fd Field, item string) string {
	if at := slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == item }); at >= 0 && fd.Choices[at].Label != "" {
		return named(fd.Choices[at].Label)
	}
	if fd.Says != nil {
		return named(fd.Says(item))
	}
	return named(item)
}

// Update processes Bubble Tea messages and runs form callbacks. Pointer motion and release
// do not trigger external card mutations.
func (f *Form) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	f.rev++
	switch msg.(type) {
	case tea.MouseMotionMsg:
		if f.grip.Holding() {
			Stir()
		}
	case tea.MouseReleaseMsg:
	default:
		Stir()
	}
	switch msg := msg.(type) {
	case FolderRead:
		// Complete a pending directory read unless the field text changed meanwhile.
		if msg.Card == f && f.reading() {
			return f, f.complete()
		}
		f.waiting = ""
		return f, nil
	case wm.ActionMsg:
		return f, f.act(msg.ID)
	case tea.KeyPressMsg:
		if e := f.edit(); e != nil {
			e.Take(msg)
			f.sync()
			return f, nil
		}
		fd := f.field()
		if msg.Text == "" || fd == nil || fd.Kind != FieldChoice {
			return f, nil
		}
		// Typing a letter jumps to the next choice starting with that character.
		lower := strings.ToLower(msg.Text)
		start := choiceAt(fd)
		for k := 1; k <= len(fd.Choices); k++ {
			c := fd.Choices[(start+k+len(fd.Choices))%len(fd.Choices)]
			if strings.HasPrefix(strings.ToLower(c.Label), lower) {
				fd.Value = c.Value
				delete(f.errs, fd.ID)
				return f, f.changed(*fd)
			}
		}
	case tea.PasteMsg, tea.ClipboardMsg:
		if e := f.edit(); e != nil {
			e.Take(msg)
			f.sync()
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return f, f.click(msg.X, msg.Y)
		}
	case tea.MouseMotionMsg:
		pressed := msg.Button == tea.MouseLeft
		if top, held := f.grip.Drag(f.rail(), msg.Y, pressed); held {
			return f, f.scrollTo(top)
		}
		f.pane.drag(msg.Y, pressed, f.env)
	case tea.MouseReleaseMsg:
		f.grip.Release()
		f.pane.release()
	case tea.MouseWheelMsg:
		step := wheelStep(&f.turns, msg)
		if step == 0 {
			return f, nil
		}
		if f.pane.wheel(msg.Y, step) {
			return f, nil
		}
		if f.railed {
			return f, f.scrollTo(f.top + step)
		}
		d := -1
		if step > 0 {
			d = 1
		}
		return f, f.moveTo(f.next(f.focus, d))
	}
	return f, nil
}

// act runs a form action, checking caller actions before built-in handlers.
func (f *Form) act(id string) tea.Cmd {
	if fn, ok := f.spec.Actions[id]; ok {
		return fn(f)
	}
	// Help pane paging keys scroll only the help text.
	if f.pane.act(id) {
		return nil
	}
	if e := f.edit(); e != nil {
		if cmd, ok := e.Action(id); ok {
			f.sync()
			return cmd
		}
	}
	switch id {
	case "form.next":
		return f.moveTo(f.next(f.focus, 1))
	case "form.prev":
		return f.moveTo(f.next(f.focus, -1))
	case "form.submit":
		return f.submit()
	case "form.cancel":
		if f.spec.Cancel != nil {
			return f.spec.Cancel(f)
		}
	case "form.complete":
		return f.complete()
	case "form.enter":
		if next := f.next(f.focus, 1); f.rows()[next].submit || f.typedOnly() && f.last() {
			return f.submit()
		}
		return f.moveTo(f.next(f.focus, 1))
	case "form.toggle":
		return f.toggle()
	case "form.empty":
		return f.empty()
	case "form.choice.next", "form.choice.prev":
		d := 1
		if id == "form.choice.prev" {
			d = -1
		}
		if fd := f.field(); fd != nil {
			switch fd.Kind {
			case FieldChoice:
				f.cycle(fd, d)
				return f.changed(*fd)
			case FieldBool:
				if on := strconv.FormatBool(d > 0); on != fd.Value {
					fd.Value = on
					delete(f.errs, fd.ID)
					return f.changed(*fd)
				}
			}
		}
	}
	return nil
}

// CopySelection copies the focused field text when all of it is selected.
func (f *Form) CopySelection() (tea.Cmd, bool) {
	e := f.edit()
	if e == nil {
		return nil, false
	}
	cmd, ok := e.Action("text.copy")
	if ok {
		f.rev++
	}
	return cmd, ok
}

// SelectAll selects all text in the focused field so the next key replaces it.
func (f *Form) SelectAll() {
	if e := f.edit(); e != nil {
		e.SelectAll()
		f.rev++
	}
}

// emptiable reports whether the clear action applies to the focused field.
func emptiable(fd *Field) bool {
	return fd != nil && fd.Value != "" && (typed(fd.Kind) || fd.Kind == FieldChoice && fd.Unset || fd.Kind == FieldList && !fd.Required)
}

// empty clears the focused field's text or choice value.
func (f *Form) empty() tea.Cmd {
	fd := f.field()
	if !emptiable(fd) {
		return nil
	}
	if e := f.edit(); e != nil {
		e.SetValue("")
		f.sync()
		return f.changed(*fd)
	}
	fd.Value = ""
	delete(f.errs, fd.ID)
	return f.changed(*fd)
}

// click focuses or toggles the row at row y, or handles scrollbar and help pane clicks.
// Clicks on the separator rule between fields and help are ignored.
func (f *Form) click(x, y int) tea.Cmd {
	if f.pane.click(x, y, f.w, f.env) {
		return nil
	}
	if y < 0 || y >= f.h {
		return nil
	}
	if f.railed && x >= f.w-space.Rail {
		return f.railClick(y)
	}
	lines := f.layout(f.w)
	at := y + f.top
	if at < 0 || at >= len(lines) {
		return nil
	}
	if r := lines[at].row; r >= 0 && f.focusable(f.rows()[r]) {
		if r == f.focus {
			return f.toggle()
		}
		return f.moveTo(r)
	}
	return nil
}

// formLine represents a single rendered form line and its associated row index (-1 for intro or gap lines).
type formLine struct {
	text string
	row  int
	// cursor is the caret column on a typed field, or -1 if none.
	cursor int
	// lit highlights the line across the full row width rather than stopping at the last text column.
	lit bool
}

// valueLeast is the minimum width for an inline value; labelLeast is the minimum label column width before wrapping.
const valueLeast, labelLeast = 8, 8

// choiceOpen and choiceClose bracket a focused choice or list value to indicate left/right cycling keys.
const choiceOpen, choiceClose = "‹ ", " ›"

// columns computes the label and value column layout within tw columns. Side-by-side mode sizes the label column
// to the widest visible or hidden label; narrower widths stack values below labels with room for choice markers.
func (f *Form) columns(tw int) (labelW, gapW, valueW int, stacked bool) {
	if tw < labelLeast+render.ColumnGap+valueLeast {
		gapW = ansi.StringWidth(choiceOpen)
		if tw-gapW < textLeast+ansi.StringWidth(choiceClose) {
			gapW = 0
		}
		return tw, gapW, max(tw-gapW, 1), true
	}
	n := 0
	for _, fd := range f.fields {
		if fd.Kind != FieldButton && fd.Kind != FieldNote {
			n = max(n, ansi.StringWidth(fd.Label))
		}
	}
	labelW = min(n, tw-render.ColumnGap-valueLeast)
	return labelW, render.ColumnGap, tw - labelW - render.ColumnGap, false
}

// layout returns all rendered lines at width w, recomputing only when form state or theme changed.
func (f *Form) layout(w int) []formLine {
	key := f.key(w)
	if f.laid.ok && f.laid.key == key {
		return f.laid.lines
	}
	lines, unfit := f.lay(w)
	f.laid = formLayout{ok: true, key: key, lines: lines, unfit: unfit}
	return lines
}

// lay builds all form lines for width w and collects IDs of fields whose validation errors overflow inline space.
// Help text and completion offers render in the help pane so field heights remain stable across focus changes.
func (f *Form) lay(w int) ([]formLine, []string) {
	t := f.env.Theme
	tw, hw := textWidth(w), lineWidth(w)
	blank := formLine{row: -1, cursor: -1}
	var out []formLine
	var unfit []string
	// gapped tracks whether a blank separator line already precedes the next block.
	gapped := true
	sep := func() {
		if !gapped {
			for range space.Gap {
				out = append(out, blank)
			}
			gapped = true
		}
	}
	add := func(line formLine) {
		out = append(out, line)
		gapped = false
	}
	var intro []string
	for _, line := range f.spec.Intro {
		for _, part := range wrapWords(line, tw) {
			intro = append(intro, leadPad+dimmed(part, t))
		}
	}
	// Lock intro height to its initial row count at this width so content below never shifts upward.
	f.introW, f.introN = w, heldCount(f.introW == w, f.introN, len(intro))
	for k := range f.introN {
		line := ""
		if k < len(intro) {
			line = intro[k]
		}
		add(formLine{text: line, row: -1, cursor: -1})
	}
	sep()
	labelW, gapW, vw, stacked := f.columns(tw)
	vx := space.Lead + gapW
	if !stacked {
		vx += labelW
	}
	accent := lipgloss.NewStyle().Foreground(t.Accent)
	lit := lipgloss.NewStyle().Background(t.Ghost)
	toValue := strings.Repeat(" ", vx-space.Lead)
	// pendingGap tracks whether the preceding row added lines underneath, requiring a blank separator before the next row.
	owed := false
	for i, r := range f.rows() {
		focused := i == f.focus
		mark := leadPad
		if focused {
			mark = markLead(t.Glyphs.Cursor, func(s string) string { return render.Paint(accent, s) })
		}
		// first builds a single full-width row without a value column (more-options or button row).
		first := func(text string) formLine {
			if focused {
				text = render.Paint(lit, padRight(text, hw))
			}
			return formLine{text: text, row: i, cursor: -1, lit: focused}
		}
		// button appends a button row at the value column with the focus marker on its first line.
		button := func(label string) {
			lead := mark
			for _, part := range f.button(label, focused, vw) {
				add(first(lead + toValue + part))
				lead = leadPad
			}
		}
		if owed || r.submit {
			sep()
		}
		owed = false
		switch {
		case r.submit:
			button(cmp.Or(f.spec.Submit, lang.T("Done")))
			continue
		case r.more:
			word := lang.T("▸ More options")
			if f.more {
				word = lang.T("▾ Fewer options")
			}
			lead := mark
			for _, part := range wrapWords(word, tw) {
				add(first(lead + render.Dim(part, t)))
				lead = leadPad
			}
			continue
		}
		fd := f.fields[r.field]
		switch fd.Kind {
		case FieldNote:
			sep()
			for _, part := range wrapWords(fd.Label, tw) {
				add(formLine{text: leadPad + render.Dim(part, t), row: i, cursor: -1})
			}
			owed = true
			continue
		case FieldButton:
			button(fd.Label)
			continue
		}
		// Place numeric units inline when width permits, otherwise on a sub-row so height stays invariant.
		// Inline validation errors appear only when they fit without altering value wrapping; otherwise color the value and emit a toast.
		least := min(valueLeast, vw)
		tail := ""
		var below []string
		if fd.Unit != "" {
			unit := render.Dim(fd.Unit, t)
			if vw-ansi.StringWidth(" "+unit) >= least {
				tail = " " + unit
			} else {
				below = append(below, wrapWords(unit, vw)...)
			}
		}
		cw := max(vw-ansi.StringWidth(tail), 1)
		cells, before, cx, cy := f.valueCells(fd, cw, gapW, focused, false)
		if refused := f.errs[fd.ID]; refused != "" {
			said := " " + render.Bad(refused, t)
			inline := false
			if room := vw - ansi.StringWidth(tail+said); room >= least {
				if beside, b, x, y := f.valueCells(fd, room, gapW, focused, false); len(beside) == len(cells) {
					tail, cw, cells, before, cx, cy, inline = tail+said, room, beside, b, x, y, true
				}
			}
			if !inline {
				unfit = append(unfit, fd.ID)
				cells, before, cx, cy = f.valueCells(fd, cw, gapW, focused, true)
			}
		}
		right := slices.Clone(cells)
		if tail != "" {
			right[0] = padRight(right[0], cw) + tail
		}
		right = append(right, below...)
		owed = len(below) > 0
		label := lipgloss.NewStyle().Foreground(t.TextDim)
		if focused {
			label = lipgloss.NewStyle().Foreground(t.Text).Bold(true)
		}
		// row builds a single form line, highlighted when focused and containing a label or value.
		row := func(text string, k int, shown bool) formLine {
			line := formLine{text: text, row: i, cursor: -1, lit: focused && shown}
			if line.lit {
				line.text = render.Paint(lit, padRight(text, hw))
			}
			if cx >= 0 && k == cy {
				line.cursor = vx + cx
			}
			return line
		}
		// Prefix the value gap with the opening marker on the first row, or selected padding on selected text rows.
		opening := strings.Repeat(" ", max(gapW-ansi.StringWidth(before), 0)) + before
		between := strings.Repeat(" ", gapW)
		gapAt := func(k int) string {
			switch {
			case k == 0:
				return opening
			case k < len(cells) && before == selectedBlank(t):
				return opening
			}
			return between
		}
		labels := wrapWords(fd.Label, labelW)
		if stacked {
			lead := mark
			if fd.Label != "" {
				for _, part := range labels {
					add(row(lead+render.Paint(label, part), -1, true))
					lead = leadPad
				}
			}
			for k, part := range right {
				add(row(lead+gapAt(k)+part, k, k < len(cells)))
				lead = leadPad
			}
			continue
		}
		for k := range max(len(labels), len(right)) {
			lead, gap := leadPad, gapAt(k)
			if k == 0 {
				lead = mark
			}
			text := lead
			if k < len(labels) {
				text += padRight(render.Paint(label, labels[k]), labelW)
			} else {
				text += strings.Repeat(" ", labelW)
			}
			text += gap
			if k < len(right) {
				text += right[k]
			}
			add(row(text, k, k < len(cells)))
		}
	}
	return out, unfit
}

// helpLines builds the help pane lines for a field (help text followed by choice description if present). Notes have no help.
func (f *Form) helpLines(fd Field) []string {
	return f.helpWith(fd, choiceAt(&fd))
}

// helpWith builds help pane lines for a field with choice index c (-1 if unmatched).
func (f *Form) helpWith(fd Field, c int) []string {
	if fd.Kind == FieldNote {
		return nil
	}
	t := f.env.Theme
	var help, meaning []string
	if fd.Help != "" {
		help = strings.Split(dimLines(fd.Help, t), "\n")
	}
	if fd.Kind == FieldChoice && c >= 0 && c < len(fd.Choices) && fd.Choices[c].Meaning != "" {
		meaning = []string{render.Dim(fd.Choices[c].Meaning, t)}
	}
	return render.Blocks(help, meaning)
}

// statused reports whether the form contains any path-completing text field that needs help pane status rows.
func (f *Form) statused() bool {
	return slices.ContainsFunc(f.fields, func(fd Field) bool { return typed(fd.Kind) && f.completes(&fd) })
}

// statusRows returns the fixed row count reserved for path field completion status in the help pane at width w.
func (f *Form) statusRows(w int) int {
	if !f.statused() {
		return 0
	}
	t, tw := f.env.Theme, textWidth(w)
	if s := &f.status; s.ok && s.tw == tw && s.look == t.ID() {
		return s.n
	}
	reading := strings.Repeat("x", spinnerWidth(t)) + " " + lang.T(formReading)
	n := 1
	for _, text := range []string{reading, lang.T("Nothing matches."), foundCount(pathLook, lang.Window().Number(pathLook))} {
		n = max(n, len(wrapWords(text, tw)))
	}
	f.status = formStatus{ok: true, tw: tw, look: t.ID(), n: n}
	return n
}

// formStatus caches the help pane status row count for a text width and theme.
type formStatus struct {
	ok   bool
	tw   int
	look theme.ID
	n    int
}

// needed computes and caches the maximum help line count across all visible and hidden fields at width w.
func (f *Form) needed(w int) int {
	if n := &f.need; n.ok && n.w == w && n.placed == f.placed {
		return n.n
	}
	most := 0
	for _, fd := range f.fields {
		most = max(most, len(f.pane.wrap(f.helpWith(fd, -1), w)))
		if fd.Kind == FieldChoice {
			for c := range fd.Choices {
				most = max(most, len(f.pane.wrap(f.helpWith(fd, c), w)))
			}
		}
	}
	f.need = formNeed{ok: true, w: w, placed: f.placed, n: most}
	return most
}

// paneRows computes the help pane height at width w and total height h so fields stay aligned as focus moves.
func (f *Form) paneRows(w, h int) (help, status int) {
	status = f.statusRows(w)
	if need := f.needed(w); need > 0 {
		help = min(need, detailRows, max(h/2, 1))
	}
	return help, status
}

// statusRow returns the wrapped help pane status lines (spinner while reading, completion matches, or blank rows).
func (f *Form) statusRow(w int) string {
	t := f.env.Theme
	text := ""
	switch {
	case f.reading():
		text = Spinning(lang.T(formReading), f.since, t)
	case f.found.shown:
		text = render.Warm(f.found.line(textWidth(w)), t)
	}
	rows := make([]string, f.statusRows(w))
	if text != "" {
		for k, part := range wrapWords(text, textWidth(w)) {
			if k < len(rows) {
				rows[k] = lined(part, w)
			}
		}
	}
	return strings.Join(rows, "\n")
}

// buttonPad is the horizontal padding inside each side of a button box.
const buttonPad = 1

// button renders a uniformly padded button block within vw columns, falling back to unboxed text on very narrow widths.
func (f *Form) button(label string, focused bool, vw int) []string {
	t := f.env.Theme
	style := lipgloss.NewStyle().Foreground(t.On(t.SteelBright)).Background(t.SteelBright)
	if focused {
		style = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Accent).Bold(true)
	}
	if vw-2*buttonPad < textLeast {
		// Fall back to unboxed button text when the column cannot fit side padding and a wide rune.
		ink := lipgloss.NewStyle().Foreground(t.SteelBright)
		if focused {
			ink = lipgloss.NewStyle().Foreground(t.Accent).Bold(true)
		}
		rows := wrapWords(label, max(vw, 1))
		for k, part := range rows {
			rows[k] = render.Paint(ink, part)
		}
		return rows
	}
	parts := wrapWords(label, vw-2*buttonPad)
	widest := 0
	for _, part := range parts {
		widest = max(widest, ansi.StringWidth(part))
	}
	pad := strings.Repeat(" ", buttonPad)
	rows := make([]string, len(parts))
	for k, part := range parts {
		rows[k] = render.Paint(style, pad+padRight(part, widest)+pad)
	}
	return rows
}

// selectedStyle returns the highlight style for pre-selected text values.
func selectedStyle(t theme.Theme) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice)
}

// selectedBlank returns a padded blank using the pre-selected highlight style.
func selectedBlank(t theme.Theme) string { return selectedStyle(t).Render(" ") }

// dimLines dims each line individually so multi-line help text retains styling across wraps.
func dimLines(text string, t theme.Theme) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = render.Dim(line, t)
	}
	return strings.Join(lines, "\n")
}

// valueCells wraps and styles a field value within cw columns, returning display rows, choice prefix marker,
// and caret coordinates (cx < 0 for non-text or unfocused fields).
func (f *Form) valueCells(fd Field, cw, gapW int, focused, bad bool) (cells []string, before string, cx, cy int) {
	t := f.env.Theme
	accent := lipgloss.NewStyle().Foreground(t.Accent)
	alarm := lipgloss.NewStyle().Foreground(t.Alarm)
	marks := gapW >= ansi.StringWidth(choiceOpen) && cw-ansi.StringWidth(choiceClose) >= textLeast
	marked := func(words string) ([]string, string, int, int) {
		room := cw
		if marks {
			room -= ansi.StringWidth(choiceClose)
		}
		rows := wrapWords(words, max(room, 1))
		if bad {
			for k, row := range rows {
				rows[k] = render.Paint(alarm, row)
			}
		}
		if !focused || !marks {
			return rows, "", -1, 0
		}
		rows[len(rows)-1] += render.Paint(accent, choiceClose)
		return rows, render.Paint(accent, choiceOpen), -1, 0
	}
	switch fd.Kind {
	case FieldBool:
		// Keep both boolean labels the same height so toggling does not shift rows below.
		off, on := wrapWords("[ ] "+lang.T("No"), cw), wrapWords("[x] "+lang.T("Yes"), cw)
		rows := off
		if fd.Value == "true" {
			rows = on
		}
		for len(rows) < max(len(off), len(on)) {
			rows = append(rows, "")
		}
		for k, row := range rows {
			switch {
			case bad:
				rows[k] = render.Paint(alarm, row)
			case focused:
				rows[k] = render.Paint(accent, row)
			}
		}
		return rows, "", -1, 0
	case FieldChoice:
		label := fd.Value
		if c := choiceAt(&fd); c >= 0 {
			label = fd.Choices[c].Label
		} else if fd.Says != nil && label != "" {
			label = fd.Says(label)
		}
		return marked(drawn(label))
	case FieldList:
		items := ItemsOf(fd.Value)
		said := make([]string, len(items))
		for i, item := range items {
			said[i] = itemWords(fd, item)
		}
		return marked(strings.Join(said, ", "))
	}
	e := f.editOf(fd.ID)
	if e == nil {
		rows := wrapWords(drawn(fd.Value), cw)
		if bad {
			for k, row := range rows {
				rows[k] = render.Paint(alarm, row)
			}
		}
		return rows, "", -1, 0
	}
	room := cw
	if cw-1 >= textLeast {
		room = cw - 1
	}
	rows, x, y := e.Wrapped(room)
	text := lipgloss.NewStyle().Foreground(t.Text)
	boxed := false
	switch {
	case focused && e.Whole() && gapW >= 1 && room < cw:
		text, boxed = selectedStyle(t), true
	case focused && e.Whole():
		text = lipgloss.NewStyle().Foreground(t.Ice)
	case bad:
		text = alarm
	}
	for k, row := range rows {
		switch {
		case boxed:
			rows[k] = render.Paint(text, padRight(row, cw))
		case row != "":
			rows[k] = render.Paint(text, row)
		}
	}
	if !focused {
		return rows, "", -1, 0
	}
	if boxed {
		return rows, selectedBlank(t), x, y
	}
	return rows, "", x, y
}

// editOf returns the line editor for field id, or nil if it is not a text field.
func (f *Form) editOf(id string) *field.Field {
	for i, fd := range f.fields {
		if fd.ID == id {
			return f.edits[i]
		}
	}
	return nil
}

// View renders the form and help pane, repainting only the status row for spinner ticks or skipping unchanged frames.
func (f *Form) View(w, h int) string {
	if narrow(w) {
		// Clear hit-test state when the viewport is too narrow to render fields cleanly.
		f.w, f.h, f.railed, f.cx = w, 0, false, -1
		f.grip.Drop()
		f.pane.hide()
		f.drawn.ok = false
		return blank(h)
	}
	key := f.key(w)
	d := &f.drawn
	if !d.ok || d.key != key || d.h != h {
		head, status := f.draw(w, h)
		*d = formShot{ok: true, key: key, h: h, head: head, status: status, spin: -1}
	}
	if !d.status {
		return d.head
	}
	spin := 0
	if f.reading() {
		spin = f.spun + 1
	}
	if d.view == "" || d.spin != spin {
		d.view, d.spin = d.head+"\n"+f.statusRow(w), spin
	}
	return d.view
}

// draw renders the scrollable field list and help pane at size (w, h), emitting any overflowing error toasts.
func (f *Form) draw(w, h int) (string, bool) {
	f.w = w
	lines := f.layout(w)
	f.tell()
	help, status := f.paneRows(w, h)
	area := h
	if pane := help + status; pane > 0 && h-ruled-pane >= 1 {
		area = h - ruled - pane
	} else {
		help, status = 0, 0
	}
	f.h = area
	f.railed, f.n = area > 0 && len(lines) > area, len(lines)
	if !f.railed {
		f.grip.Drop()
	}
	if f.reveal {
		f.reveal = false
		first, last := -1, -1
		for i, l := range lines {
			if l.row == f.focus {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		if first >= 0 {
			if first < f.top {
				f.top = first
			}
			if last >= f.top+area {
				f.top = last - area + 1
			}
		}
	}
	f.top = max(min(f.top, len(lines)-area), 0)
	f.cx = -1
	var out []string
	for i := f.top; i < len(lines) && len(out) < area; i++ {
		if lines[i].cursor >= 0 {
			f.cx, f.cy = lines[i].cursor, len(out)
		}
		out = append(out, render.Fit(lines[i].text, lineWidth(w)))
	}
	for len(out) < area {
		out = append(out, "")
	}
	if f.railed {
		out = f.side.Lay(f.rail(), out, w, f.env.Theme)
	}
	if help+status == 0 {
		f.pane.hide()
		return strings.Join(out, "\n"), false
	}
	out = append(append(append(out, gaps()...), render.Divider(w, f.env.Theme)), gaps()...)
	if help > 0 {
		var said []string
		if fd := f.field(); fd != nil {
			said = f.helpLines(*fd)
		}
		shown := strings.Split(f.pane.view(said, f.focus, len(out), help, w, f.env), "\n")
		for len(shown) < help {
			shown = append(shown, "")
		}
		out = append(out, shown...)
	} else {
		f.pane.hide()
	}
	return strings.Join(out, "\n"), status > 0
}

// tell emits one error toast per overflowing field validation error, resetting once the error clears or changes.
func (f *Form) tell() {
	for id, text := range f.told {
		if f.errs[id] != text {
			delete(f.told, id)
		}
	}
	for _, id := range f.laid.unfit {
		text := f.errs[id]
		if text == "" || f.told[id] == text {
			continue
		}
		f.told[id] = text
		said := text
		for _, fd := range f.fields {
			if fd.ID == id && fd.Label != "" {
				said = lang.T("%s: %s", fd.Label, text)
			}
		}
		f.env.run(wm.Notify(said, wm.Error))
	}
}

// rail returns the scrollbar for overflowing field lines, highlighted under the pointer.
func (f *Form) rail() Scrollbar {
	return f.grip.On(Scrollbar{Height: f.h, Total: f.n, Offset: f.top, Visible: f.h})
}

// onRail reports whether the cell lies on the field scrollbar rail while overflowing.
func (f *Form) onRail(x, y int) bool { return f.railed && x >= f.w-space.Rail && y >= 0 && y < f.h }

// Grabs reports whether a press grabs the field or help pane scrollbar thumb.
func (f *Form) Grabs(x, y int) bool {
	if f.onRail(x, y) && f.rail().OnTrack(y) {
		return true
	}
	return f.pane.grabs(x, y, f.w, f.env)
}

// Hover updates scrollbar hover state for the field and help panes, returning true if the highlight changed.
func (f *Form) Hover(x, y int) bool {
	rows := f.grip.Hover(f.rail(), y, x >= 0 && f.onRail(x, y))
	help := f.pane.hover(x, y, f.w, f.env)
	if rows || help {
		f.rev++
		return true
	}
	return false
}

// Wheels scrolls an overflowing field or help pane on mouse wheel input.
func (f *Form) Wheels(x, y int) bool {
	return f.railed && y >= 0 && y < f.h || f.pane.overflows() && f.pane.covers(y)
}

// railClick handles scrollbar cap clicks (page) and track clicks (thumb grab).
func (f *Form) railClick(y int) tea.Cmd {
	switch hit, top := f.grip.Press(f.rail(), y); hit {
	case ScrollPageUp:
		return f.scrollTo(f.top - max(f.h-1, 1))
	case ScrollPageDown:
		return f.scrollTo(f.top + max(f.h-1, 1))
	case ScrollJump:
		return f.scrollTo(top)
	}
	return nil
}

// scrollTo jumps to top without forcing focus onto the visible region.
func (f *Form) scrollTo(top int) tea.Cmd {
	lines := f.layout(f.w)
	f.top = min(max(top, 0), max(len(lines)-f.h, 0))
	f.reveal = false
	return nil
}

// Rows returns the total form height at width w, including fields, divider rule, help pane, and path status row.
func (f *Form) Rows(w int) int {
	n := len(f.layout(w))
	if help, status := f.paneRows(w, 2*detailRows); help+status > 0 {
		n += ruled + help + status
	}
	return n
}

// Cursor returns the terminal cursor position inside the focused text field, or nil if hidden or scrolled out of view.
func (f *Form) Cursor() *tea.Cursor {
	if f.cx < 0 {
		return nil
	}
	return tea.NewCursor(f.cx, f.cy)
}

// wrapWords wraps text at word boundaries (and breaks long words) within width cells, preserving leading indentation
// only on the first line and converting tabs to spaces so width measurement matches terminal output.
func wrapWords(text string, width int) []string {
	lines := strings.Split(ansi.Wrap(render.Untab(text), width, ""), "\n")
	for i := 1; i < len(lines); i++ {
		lines[i] = strings.TrimLeft(lines[i], " ")
	}
	return render.Carry(lines)
}
