package cards

import (
	"cmp"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for a form: the keys on every row, on a typed row, and on a choice row
const (
	FormContext     = "form"
	FormTextContext = "form.text"
	FormPickContext = "form.pick"
)

// registerFormKeys registers the form keys, together with the hub keys.
func registerFormKeys(km *keys.Map) {
	for name, doc := range map[string]string{FormContext: "forms", FormTextContext: "form text fields", FormPickContext: "form choice fields"} {
		if keys.ContextDocs[name] == "" {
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

// FieldKind is the kind of value in a form field.
type FieldKind int

const (
	// One line of text
	FieldText FieldKind = iota
	// Text shown as dots
	FieldSecret
	// Whole or decimal number typed as text
	FieldNumber
	// Yes or no
	FieldBool
	// A choice from a set
	FieldChoice
	// A line of text without an answer
	FieldNote
	// A button that runs a caller action when pressed
	FieldButton
	// FieldList is a list of items, changed in an editor over the form.
	// Items from a known set are ticked, and any other item is typed.
	// Its value is what ItemsValue makes, and ItemsOf reads it.
	FieldList
)

// Choice is one of a field's choices: the sent value and the shown words.
type Choice struct {
	Value   string
	Label   string
	Meaning string
}

// Field is one form field.
type Field struct {
	ID    string
	Label string
	// Help is one line shown under the field while it has the cursor
	Help string
	Kind FieldKind
	// Value is the field's text, a choice's value, or a switch's true or false
	Value    string
	Choices  []Choice
	Required bool
	// Unset lets the empty key leave a choice without a value.
	Unset bool
	// Unit is the unit for a typed number or duration, shown dim after the field.
	Unit string
	// More keeps the field behind the more options row until that row opens
	More bool
	// Picked makes the caller's picker choose the value regardless of the choice count, such as a picker that ticks several values
	Picked bool
	// Says returns a choice's text for a value outside its choices. When nil, the choice shows the value itself
	Says func(value string) string
	// Select selects the opening text, so the first typed key replaces it and a cursor key keeps it
	Select bool
	// Check says what is wrong with a value, empty when it is fine.
	// A list field checks each typed item with it.
	Check func(value string) string
	// Ordered lets a list's items move up and down.
	// Adding is what a list's add row says, such as "Add a skill".
	Ordered bool
	Adding  string
	// Path is the kind of local path in the field, which tab completes. For text with several paths separated like PATH, tab completes the
	// last one. PathNone means the text is not a path
	Path PathKind
	// Base is the folder for reading and completing a typed relative path, such as a session's working folder. Empty means the terminal's
	// folder
	Base string
}

// FormSpec describes a form: its fields, the action that sending runs, and the form's own keys.
type FormSpec struct {
	Title string
	// Intro has the lines above the fields, such as a command's usage line
	Intro  []string
	Fields []Field
	// Submit is the send button's word
	Submit string
	// Done receives the values by field id after every field passes its checks
	Done func(f *Form, values map[string]string) tea.Cmd
	// Cancel runs on the cancel key. When nil, the form closes nothing on its own
	Cancel func(f *Form) tea.Cmd
	// Closed runs after the form leaves its hub, sent or not, such as to stop waiting for an answer that can no longer arrive
	Closed func(f *Form) tea.Cmd
	// Pick opens a long choice list in the caller's picker. When nil, the field cycles through its choices in place
	Pick func(f *Form, field Field) tea.Cmd
	// Changed runs after a field gets an answer: a flipped switch, a made choice, or text saved when the cursor leaves the field
	Changed func(f *Form, field Field) tea.Cmd
	// Press runs a button field when it is pressed
	Press func(f *Form, field Field) tea.Cmd
	// Item returns how the caller asks for a list field's item, such as with a picker.
	// A nil asker has the item typed.
	Item func(f *Form, field Field) func(heading, was string, done func(item string) tea.Cmd) tea.Cmd
	// Context is the keymap context for the form's own actions, and Actions has those actions by id
	Context string
	Actions map[string]func(f *Form) tea.Cmd
	// Hints has the buttons for the form's own actions
	Hints []wm.Hint
}

// formRow is a form row: a field, the row that shows the extra fields, or the send button.
type formRow struct {
	field  int
	more   bool
	submit bool
}

// Form is a card of typed and picked fields, checked and sent with one key.
type Form struct {
	env    *Env
	spec   FormSpec
	fields []Field
	// edits has each typed field's line editor, and nil at the other fields
	edits []*field.Field
	// kept has each typed field's text from its last Changed call
	kept  map[string]string
	focus int
	more  bool
	busy  bool
	errs  map[string]string
	top   int
	w, h  int
	// cx and cy are the cursor's cell at the last paint, with cx below zero when there is no cursor
	cx, cy int
	// found is the last tab's result for the focused field's path, shown under the field until the text changes
	found string
	// paths has the folders read for path completion. waiting is the field and text of a tab that waits on a folder, empty while nothing
	// waits, since is the wait's start, and spun is the spinner's last drawn frame
	paths   Folders
	waiting string
	since   time.Time
	spun    int
	// rev is the form content's revision, which moves with every message and every change. laid and drawn are the last layout and drawing
	rev   uint64
	laid  formLayout
	drawn formShot
	// railed reports whether the lines ran past the rows at the last paint, beside a scrollbar, and n is the line count then. held is one
	// past the thumb row held through a drag, and side has the rows laid beside the scrollbar at the last paint.
	railed  bool
	n, held int
	side    render.Scrolled
}

// formKey is the state a form's layout depends on: its revision, the card change count, the width and the theme.
type formKey struct {
	rev, news uint64
	w         int
	look      look
}

// formLayout is a form's last layout.
type formLayout struct {
	ok    bool
	key   formKey
	lines []formLine
}

// formShot is a form's last drawn view, at its drawing height.
type formShot struct {
	ok   bool
	key  formKey
	h    int
	view string
}

// key returns the state the form's layout and drawing depend on now.
func (f *Form) key(w int) formKey {
	return formKey{rev: f.rev, news: news.Load(), w: w, look: lookOf(f.env.Theme)}
}

// Window manager interfaces that the form answers
var _ interface {
	wm.Card
	wm.Contexter
	wm.Hinter
	wm.Cursorer
	wm.Answerer
	wm.Grabber
	wm.Animator
	wm.Waker
	Closer
} = (*Form)(nil)

// formReading is the text under a field while its tab waits on a folder read.
const formReading = "Reading the folder..."

// reading reports whether a tab waits on a folder for the focused field's text.
func (f *Form) reading() bool {
	fd := f.field()
	return f.waiting != "" && fd != nil && f.waiting == fd.ID+"\x00"+fd.Value
}

// Animate turns the spinner while a tab waits on a folder read, and the form draws again only when the frame moved.
func (f *Form) Animate(float64) bool {
	if !f.reading() {
		return false
	}
	frame := SpinFrame(f.since)
	if frame == f.spun {
		return false
	}
	f.spun = frame
	f.rev++
	return true
}

// Awake keeps the frames coming while a tab waits on a folder.
func (f *Form) Awake() bool { return f.reading() }

// Closed runs when the hub reports that the form left it.
func (f *Form) Closed() tea.Cmd {
	if f.spec.Closed != nil {
		return f.spec.Closed(f)
	}
	return nil
}

// pathLook is the number of paths a tab checks to complete one, and pathNamed is the number it lists under the field.
const pathLook, pathNamed = 400, 12

// Answers reports whether the form uses the action: tab completes only in a path field, and moves to the next field in any other field.
func (f *Form) Answers(id string) bool {
	if id != "form.complete" {
		return true
	}
	fd := f.field()
	return fd != nil && typed(fd.Kind) && fd.Path != PathNone
}

// complete completes the focused field's path. It puts a single match into the field, or the common start of several matches, and it shows
// their names under the field when that start is already typed. Folders are read off the UI loop: for a folder that is not read yet, the tab
// completes after the read, unless the text changed in the meantime.
func (f *Form) complete() tea.Cmd {
	fd := f.field()
	if fd == nil || fd.Path == PathNone {
		return nil
	}
	base := f.env.ProjectDir
	if f.env.WorkDir != nil {
		base = f.env.WorkDir()
	}
	if fd.Base != "" {
		base = fd.Base
	}
	// Text with several paths separated like PATH has its last path completed, and the paths before it stay unchanged
	before, word := "", fd.Value
	offers, ready, read := f.paths.Offers(f, word, base, fd.Path, pathLook)
	if at := strings.LastIndexByte(word, os.PathListSeparator); ready && len(offers) == 0 && at >= 0 {
		var again tea.Cmd
		before, word = word[:at+1], word[at+1:]
		offers, ready, again = f.paths.Offers(f, word, base, fd.Path, pathLook)
		read = tea.Batch(read, again)
	}
	f.found = ""
	if wait := fd.ID + "\x00" + fd.Value; !ready {
		// A repeated wait for the same text keeps its spinner turning from its current frame
		if f.waiting != wait {
			f.since = time.Now()
		}
		f.waiting = wait
		return read
	}
	f.waiting = ""
	switch len(offers) {
	case 0:
		f.found = lang.T("Nothing matches.")
		return read
	case 1:
		f.SetValue(fd.ID, before+offers[0].Text)
		return read
	}
	common := offers[0].Text
	for _, offer := range offers[1:] {
		// Trim whole letters, never part of one
		for !strings.HasPrefix(offer.Text, common) {
			_, size := utf8.DecodeLastRuneInString(common)
			common = common[:len(common)-size]
		}
	}
	if len(common) > len(word) {
		f.SetValue(fd.ID, before+common)
		return read
	}
	var names []string
	for _, offer := range offers[:min(len(offers), pathNamed)] {
		names = append(names, offer.Display)
	}
	f.found = strings.Join(names, "  ")
	if len(offers) > pathNamed {
		more := len(offers) - pathNamed
		f.found += "  " + lang.N(more, "+%s more", "+%s more", lang.Window().Number(more))
	}
	return read
}

// NewForm builds a form from the spec, with the cursor on its first field.
func NewForm(env *Env, spec FormSpec) *Form {
	f := &Form{env: env, spec: spec, errs: map[string]string{}, cx: -1}
	f.place(spec.Fields)
	f.focus = f.next(-1, 1)
	return f
}

// place takes the fields in, with a line editor for each typed field.
func (f *Form) place(fields []Field) {
	f.fields = slices.Clone(fields)
	f.edits = make([]*field.Field, len(f.fields))
	f.kept = map[string]string{}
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
}

// SetFields replaces the fields, such as when an answer shows or hides other fields, and the cursor stays on its field.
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

// Commit sets a field's value and passes it to Changed, like a choice made in the caller's picker.
func (f *Form) Commit(id, value string) tea.Cmd {
	f.SetValue(id, value)
	for _, fd := range f.fields {
		if fd.ID == id {
			return f.changed(fd)
		}
	}
	return nil
}

// changed passes an answer to Changed.
func (f *Form) changed(fd Field) tea.Cmd {
	if typed(fd.Kind) {
		f.kept[fd.ID] = fd.Value
	}
	if f.spec.Changed == nil {
		return nil
	}
	return f.spec.Changed(f, fd)
}

// leave passes the focused field's text to Changed when it differs from the text passed last.
func (f *Form) leave() tea.Cmd {
	if fd := f.field(); fd != nil && typed(fd.Kind) && f.kept[fd.ID] != fd.Value {
		return f.changed(*fd)
	}
	return nil
}

// moveTo moves the cursor to row i and saves the text of the field it leaves.
func (f *Form) moveTo(i int) tea.Cmd {
	if i == f.focus {
		return nil
	}
	cmd := f.leave()
	f.focus, f.found = i, ""
	return cmd
}

// edit returns the focused field's line editor, nil when the field is not typed.
func (f *Form) edit() *field.Field {
	if r := f.row(); r.field >= 0 {
		return f.edits[r.field]
	}
	return nil
}

// sync copies the focused field's text out of its editor.
func (f *Form) sync() {
	if r := f.row(); r.field >= 0 && f.edits[r.field] != nil {
		fd := &f.fields[r.field]
		if v := f.edits[r.field].Value(); v != fd.Value {
			fd.Value = v
			f.found = ""
			delete(f.errs, fd.ID)
		}
	}
}

func (f *Form) Title() string { return f.spec.Title }
func (f *Form) Init() tea.Cmd { return nil }

// typedOnly reports whether every field is typed. Such a form has neither a button row nor a more options row: enter moves from field to
// field and sends from the last field, and each field always shows its help under it.
func (f *Form) typedOnly() bool {
	return len(f.fields) > 0 && !slices.ContainsFunc(f.fields, func(fd Field) bool { return !typed(fd.Kind) })
}

// rows returns the rows in display order, with the extra fields only after they are opened.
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

// focusable reports whether a row takes the cursor. Notes are read-only.
func (f *Form) focusable(r formRow) bool { return r.field < 0 || f.fields[r.field].Kind != FieldNote }

// next returns the next focusable row from i in direction d, and i when no row is focusable.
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

// field returns the focused field, nil on the more options and send rows.
func (f *Form) field() *Field {
	if r := f.row(); r.field >= 0 {
		return &f.fields[r.field]
	}
	return nil
}

// typed reports whether a field kind is typed.
func typed(k FieldKind) bool { return k == FieldText || k == FieldSecret || k == FieldNumber }

func (f *Form) Contexts() []string {
	out := []string{}
	if f.spec.Context != "" {
		out = append(out, f.spec.Context)
	}
	if fd := f.field(); fd != nil && typed(fd.Kind) {
		return append(out, FormTextContext, FormContext, keys.Text)
	}
	return append(out, FormPickContext, FormContext)
}

// last reports whether the focused row is the last focusable row, where enter sends a form of typed fields.
func (f *Form) last() bool { return f.next(f.focus, 1) == f.focus }

// Hints returns the form's buttons: enter's action on the focused row, then sending the form when enter does something else, then the
// form's own buttons. A form of typed fields shows only enter's action, which moves to the next field or sends from the last field.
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
	// A choice or a list has no text to delete, so its button shows the key that empties it
	if fd := f.field(); fd != nil && (fd.Kind == FieldChoice || fd.Kind == FieldList) && emptiable(fd) {
		hints = append(hints, wm.Hint{Action: "form.empty"})
	}
	return append(hints, f.spec.Hints...)
}

// Value returns a field's value by id, and empty text when no field has the id.
func (f *Form) Value(id string) string {
	for _, fd := range f.fields {
		if fd.ID == id {
			return fd.Value
		}
	}
	return ""
}

// SetValue sets a field's value by id.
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

// SetError shows a field's problem under it, such as a refused value, and puts the cursor on the field.
func (f *Form) SetError(id, text string) {
	f.rev++
	f.errs[id] = text
	for i, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].ID == id {
			f.focus = i
		}
	}
}

// SetBusy ignores sending while the caller waits on the last send.
func (f *Form) SetBusy(on bool) { f.busy = on }

// Values returns every field's value by id.
func (f *Form) Values() map[string]string {
	out := make(map[string]string, len(f.fields))
	for _, fd := range f.fields {
		if fd.Kind != FieldNote && fd.Kind != FieldButton {
			out[fd.ID] = fd.Value
		}
	}
	return out
}

// submit checks every field and passes the values on, with the cursor going to the first invalid field.
func (f *Form) submit() tea.Cmd {
	if f.busy {
		return nil
	}
	kept := f.leave()
	f.errs = map[string]string{}
	first := ""
	for _, fd := range f.fields {
		problem := ""
		switch v := strings.TrimSpace(fd.Value); {
		case fd.Kind == FieldNote, fd.Kind == FieldButton:
		case fd.Required && v == "":
			problem = lang.T("required")
		case fd.Kind == FieldNumber && v != "":
			if _, err := strconv.ParseFloat(v, 64); err != nil {
				problem = lang.T("a number")
			}
		}
		if problem == "" && fd.Check != nil && fd.Kind != FieldNote && fd.Kind != FieldButton && fd.Kind != FieldList {
			problem = fd.Check(fd.Value)
		}
		if problem != "" {
			f.errs[fd.ID] = problem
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

// choiceAt returns the index of the choice with the field's value, -1 when no choice has it.
func choiceAt(fd *Field) int {
	return slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == fd.Value })
}

// cycle moves a choice field by d choices, wrapping around.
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

// pickAbove is the most choices that a field cycles through in place before a picker opens instead.
const pickAbove = 8

// toggle changes the focused row: a switch flips, a choice moves on or opens its picker, the more options row opens and the button sends.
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

// openList opens a list field's editor over the form.
// Each change goes into the field at once.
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
		Field: Field{Label: fd.Label, Help: fd.Help, Check: fd.Check, Path: fd.Path, Base: fd.Base}}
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

// itemWords returns how a list field's item reads.
// A choice's label comes first, then what Says makes, then the item itself.
func itemWords(fd Field, item string) string {
	if at := slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == item }); at >= 0 && fd.Choices[at].Label != "" {
		return fd.Choices[at].Label
	}
	if fd.Says != nil {
		return fd.Says(item)
	}
	return item
}

// Update takes a message. Any message may change the form's content and, through the callbacks it runs, other cards' content, except the
// pointer moving over the form or releasing, which changes nothing outside the form.
func (f *Form) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	f.rev++
	switch msg.(type) {
	case tea.MouseMotionMsg:
		if f.held > 0 {
			Stir()
		}
	case tea.MouseReleaseMsg:
	default:
		Stir()
	}
	switch msg := msg.(type) {
	case FolderRead:
		// A tab that waited on a folder completes now, unless its text changed in the meantime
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
		// A typed letter jumps to the next choice with words starting with it
		lower := strings.ToLower(msg.Text)
		start := choiceAt(fd)
		for k := 1; k <= len(fd.Choices); k++ {
			c := fd.Choices[(start+k+len(fd.Choices))%len(fd.Choices)]
			if strings.HasPrefix(strings.ToLower(c.Label), lower) {
				fd.Value = c.Value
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
		if f.held > 0 {
			return f, f.scrollTo(f.rail().DragTo(msg.Y, f.held-1))
		}
	case tea.MouseReleaseMsg:
		f.held = 0
	case tea.MouseWheelMsg:
		d := 1
		if msg.Button == tea.MouseWheelUp {
			d = -1
		}
		return f, f.moveTo(f.next(f.focus, d))
	}
	return f, nil
}

// act runs a form action, checking the caller's own actions first.
func (f *Form) act(id string) tea.Cmd {
	if fn, ok := f.spec.Actions[id]; ok {
		return fn(f)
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
					return f.changed(*fd)
				}
			}
		}
	}
	return nil
}

// CopySelection copies the selected field's text while all of it is selected, and reports false otherwise.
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

// SelectAll selects the text of the selected field, so the next key replaces it.
func (f *Form) SelectAll() {
	if e := f.edit(); e != nil {
		e.SelectAll()
		f.rev++
	}
}

// emptiable reports whether the empty key clears the field, a choice only when it may be left unset and a list when it is not required.
func emptiable(fd *Field) bool {
	return fd != nil && fd.Value != "" && (typed(fd.Kind) || fd.Kind == FieldChoice && fd.Unset || fd.Kind == FieldList && !fd.Required)
}

// empty clears the selected field: its typed text or its choice.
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

// click places the cursor on the row painted at line y, and a second click changes the row. A click on the scrollbar pages or jumps.
func (f *Form) click(x, y int) tea.Cmd {
	if f.railed && x >= f.w-space.Rail && y >= 0 && y < f.h {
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

// formLine is one painted form line and its row, -1 for the intro and gaps.
type formLine struct {
	text string
	row  int
	// cursor is the cursor's column on a typed field, -1 when there is no cursor
	cursor int
}

// valueLeast is the narrowest value beside a label, and labelLeast is the narrowest label column before its labels wrap.
const valueLeast, labelLeast = 8, 8

// labelWidth returns the label column's width in text tw columns wide: the widest shown label, less the room that a value needs beside
// it. A longer label wraps in the column.
func (f *Form) labelWidth(tw int) int {
	n := 0
	for _, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].Kind != FieldButton && f.fields[r.field].Kind != FieldNote {
			n = max(n, ansi.StringWidth(f.fields[r.field].Label))
		}
	}
	return min(n, max(tw-render.ColumnGap-valueLeast, labelLeast))
}

// layout returns every form line at width w, laid out again only when the form changed, a card took a message or the theme changed.
func (f *Form) layout(w int) []formLine {
	key := f.key(w)
	if f.laid.ok && f.laid.key == key {
		return f.laid.lines
	}
	lines := f.lay(w)
	f.laid = formLayout{ok: true, key: key, lines: lines}
	return lines
}

// lay returns every form line in a pane w columns wide. The intro, the labels and the notes start at the text column, a gap apart from the
// blocks after them, and every value starts at the value column after the labels. The cursor's mark sits in the mark column, and the
// focused field's row is lit from the mark column to the last text column. The scrollbar's rail at the right stays clear whether or not a
// scrollbar shows, so nothing moves when one comes and goes.
func (f *Form) lay(w int) []formLine {
	t := f.env.Theme
	tw, lw := textWidth(w), lineWidth(w)
	blank := formLine{row: -1, cursor: -1}
	var out []formLine
	for _, line := range f.spec.Intro {
		for _, part := range wrapWords(line, tw) {
			out = append(out, formLine{text: leadPad + render.Dim(part, t), row: -1, cursor: -1})
		}
	}
	if len(out) > 0 {
		for range space.Gap {
			out = append(out, blank)
		}
	}
	labelW := f.labelWidth(tw)
	vx := space.Lead + labelW + render.ColumnGap
	vw := max(tw-labelW-render.ColumnGap, valueLeast)
	only := f.typedOnly()
	accent := lipgloss.NewStyle().Foreground(t.Accent)
	lit := lipgloss.NewStyle().Background(t.Ghost)
	toValue := strings.Repeat(" ", vx-space.Lead)
	for i, r := range f.rows() {
		focused := i == f.focus
		mark := leadPad
		if focused {
			mark = render.Paint(accent, t.Glyphs.Cursor) + strings.Repeat(" ", space.Lead-space.Mark)
		}
		// first returns a row's first line, lit while the row has the cursor
		first := func(text string) formLine {
			if focused {
				text = render.Paint(lit, padRight(text, lw))
			}
			return formLine{text: text, row: i, cursor: -1}
		}
		switch {
		case r.submit:
			for range space.Gap {
				out = append(out, blank)
			}
			out = append(out, first(mark+toValue+f.button(cmp.Or(f.spec.Submit, lang.T("Done")), focused)))
			continue
		case r.more:
			word := lang.T("▸ More options")
			if f.more {
				word = lang.T("▾ Fewer options")
			}
			out = append(out, first(mark+render.Dim(word, t)))
			continue
		}
		fd := f.fields[r.field]
		switch fd.Kind {
		case FieldNote:
			for _, part := range wrapWords(fd.Label, tw) {
				out = append(out, formLine{text: leadPad + render.Dim(part, t), row: i, cursor: -1})
			}
			continue
		case FieldButton:
			out = append(out, first(mark+toValue+f.button(fd.Label, focused)))
			if focused && fd.Help != "" {
				for _, part := range wrapWords(fd.Help, vw) {
					out = append(out, formLine{text: strings.Repeat(" ", vx) + render.Dim(part, t), row: i, cursor: -1})
				}
			}
			continue
		}
		if only && i > 0 {
			for range space.Gap {
				out = append(out, blank)
			}
		}
		// A number's unit follows the value on its first row. The refusal reason follows too while both leave the value its narrowest width,
		// so nothing below moves. A longer refusal goes under the value
		tail, refused := "", f.errs[fd.ID]
		if fd.Unit != "" {
			tail = " " + render.Dim(fd.Unit, t)
		}
		if said := " " + render.Bad(refused, t); refused != "" && vw-ansi.StringWidth(tail+said) >= valueLeast {
			tail, refused = tail+said, ""
		}
		cw := max(vw-ansi.StringWidth(tail), valueLeast)
		cells, before, cx, cy := f.valueCells(fd, cw, focused)
		right := slices.Clone(cells)
		if tail != "" {
			right[0] = padRight(right[0], cw) + tail
		}
		if refused != "" {
			for _, part := range wrapWords(refused, vw) {
				right = append(right, render.Bad(part, t))
			}
		}
		for _, said := range strings.Split(f.under(fd, focused, only), "\n") {
			if said == "" {
				continue
			}
			right = append(right, wrapWords(said, vw)...)
		}
		label := lipgloss.NewStyle().Foreground(t.TextDim)
		if focused {
			label = lipgloss.NewStyle().Foreground(t.Text).Bold(true)
		}
		labels := wrapWords(fd.Label, labelW)
		for k := range max(len(labels), len(right)) {
			lead, gap := leadPad, strings.Repeat(" ", render.ColumnGap)
			if k == 0 {
				lead = mark
				gap = strings.Repeat(" ", max(render.ColumnGap-ansi.StringWidth(before), 0)) + before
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
			line := formLine{text: text, row: i, cursor: -1}
			if focused && k < len(cells) {
				line.text = render.Paint(lit, padRight(text, lw))
			}
			if cx >= 0 && k == cy {
				line.cursor = vx + cx
			}
			out = append(out, line)
		}
	}
	return out
}

// under returns the text under a field: the folder being read for it, what a tab found, and its help. It shows under the focused field, or
// under every field in a form of typed fields. A choice shows its current choice's meaning when it has one.
func (f *Form) under(fd Field, focused, only bool) string {
	t := f.env.Theme
	switch {
	case only:
		var said []string
		if focused && f.reading() {
			said = append(said, Spinning(lang.T(formReading), f.since, t))
		}
		if focused && f.found != "" {
			said = append(said, render.Warm(f.found, t))
		}
		if fd.Help != "" {
			said = append(said, dimLines(fd.Help, t))
		}
		return strings.Join(said, "\n")
	case !focused:
		return ""
	case f.reading():
		if fd.Help != "" {
			return Spinning(lang.T(formReading), f.since, t) + "\n" + dimLines(fd.Help, t)
		}
		return Spinning(lang.T(formReading), f.since, t)
	case fd.Kind == FieldChoice:
		if c := choiceAt(&fd); c >= 0 && fd.Choices[c].Meaning != "" {
			return render.Dim(fd.Choices[c].Meaning, t)
		}
	case f.found != "":
		if fd.Help != "" {
			return render.Warm(f.found, t) + "\n" + dimLines(fd.Help, t)
		}
		return render.Warm(f.found, t)
	}
	if fd.Help == "" {
		return ""
	}
	return dimLines(fd.Help, t)
}

// button returns a button's label in its colors, lit in the accent while it has the cursor.
func (f *Form) button(label string, focused bool) string {
	t := f.env.Theme
	style := lipgloss.NewStyle().Foreground(t.On(t.SteelBright)).Background(t.SteelBright)
	if focused {
		style = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Accent).Bold(true)
	}
	return render.Paint(style, " "+label+" ")
}

// dimLines dims text line by line, so each line of a multi-line help keeps its color after a split.
func dimLines(text string, t theme.Theme) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = render.Dim(line, t)
	}
	return strings.Join(lines, "\n")
}

// valueCells returns a field's value in rows at most cw columns wide, wrapped so it reads in full, with the same rows whether or not the
// field has the cursor. A focused choice or list shows its marks around its words: before is the mark for the gap before the value, and the
// last row ends in the other mark. A focused typed field also returns the caret's column and row, and other fields return a negative
// column.
func (f *Form) valueCells(fd Field, cw int, focused bool) (cells []string, before string, cx, cy int) {
	t := f.env.Theme
	accent := lipgloss.NewStyle().Foreground(t.Accent)
	marked := func(words string) ([]string, string, int, int) {
		rows := wrapWords(words, max(cw-2, 1))
		if !focused {
			return rows, "", -1, 0
		}
		rows[len(rows)-1] += render.Paint(accent, " ›")
		return rows, render.Paint(accent, "‹ "), -1, 0
	}
	switch fd.Kind {
	case FieldBool:
		box := "[ ] " + lang.T("No")
		if fd.Value == "true" {
			box = "[x] " + lang.T("Yes")
		}
		if focused {
			box = render.Paint(accent, box)
		}
		return []string{box}, "", -1, 0
	case FieldChoice:
		label := fd.Value
		if c := choiceAt(&fd); c >= 0 {
			label = fd.Choices[c].Label
		} else if fd.Says != nil && label != "" {
			label = fd.Says(label)
		}
		return marked(label)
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
		return wrapWords(fd.Value, cw), "", -1, 0
	}
	// A typed field wraps one column short, leaving the caret a cell at the end of a full row
	rows, x, y := e.Wrapped(max(cw-1, 1))
	text := lipgloss.NewStyle().Foreground(t.Text)
	if focused && e.Whole() {
		// Text that the next key replaces looks selected
		text = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice)
	}
	for k, row := range rows {
		if row != "" {
			rows[k] = render.Paint(text, row)
		}
	}
	if !focused {
		return rows, "", -1, 0
	}
	return rows, "", x, y
}

// editOf returns the line editor for the field with the id, nil when the field is not typed.
func (f *Form) editOf(id string) *field.Field {
	for i, fd := range f.fields {
		if fd.ID == id {
			return f.edits[i]
		}
	}
	return nil
}

// View returns the visible lines, drawn again only when the form changed, a card took a message, or the size or the theme changed. A frame
// that only moves a spinner beside the form draws nothing in the form.
func (f *Form) View(w, h int) string {
	key := f.key(w)
	if d := &f.drawn; d.ok && d.key == key && d.h == h {
		return d.view
	}
	view := f.draw(w, h)
	f.drawn = formShot{ok: true, key: key, h: h, view: view}
	return view
}

// draw returns the visible lines at the size, keeping the focused field's rows visible, beside a scrollbar while the lines run past the rows.
func (f *Form) draw(w, h int) string {
	f.w, f.h = w, h
	lines := f.layout(w)
	f.railed, f.n = h > 0 && len(lines) > h, len(lines)
	if !f.railed {
		f.held = 0
	}
	// The focused field's rows stay visible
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
		if last >= f.top+h {
			f.top = last - h + 1
		}
	}
	f.top = max(min(f.top, len(lines)-h), 0)
	f.cx = -1
	var out []string
	for i := f.top; i < len(lines) && len(out) < h; i++ {
		if lines[i].cursor >= 0 {
			f.cx, f.cy = lines[i].cursor, len(out)
		}
		out = append(out, render.Fit(lines[i].text, lineWidth(w), f.env.Theme))
	}
	for len(out) < h {
		out = append(out, "")
	}
	if f.railed {
		out = f.side.Lay(f.rail(), out, w, f.env.Theme)
	}
	return strings.Join(out, "\n")
}

// rail returns the scrollbar beside the form's lines while they run past its rows.
func (f *Form) rail() Scrollbar {
	return Scrollbar{Height: f.h, Total: f.n, Offset: f.top, Visible: f.h}
}

// Grabs reports whether a press at the cell grabs the scrollbar's thumb.
func (f *Form) Grabs(x, y int) bool {
	return f.railed && x >= f.w-space.Rail && f.rail().OnTrack(y)
}

// railClick pages the lines for a click on a scrollbar cap and grabs the thumb for a click on its track.
func (f *Form) railClick(y int) tea.Cmd {
	g := f.rail()
	switch hit, _ := g.Hit(y); hit {
	case ScrollPageUp:
		return f.scrollTo(f.top - max(f.h-1, 1))
	case ScrollPageDown:
		return f.scrollTo(f.top + max(f.h-1, 1))
	case ScrollJump:
		f.held = g.Grab(y) + 1
		return f.scrollTo(g.DragTo(y, f.held-1))
	}
	return nil
}

// scrollTo shows the lines from top on, for a click or drag on the scrollbar. When the focused field leaves the view, the cursor moves to
// the first field that starts in the visible lines.
func (f *Form) scrollTo(top int) tea.Cmd {
	lines := f.layout(f.w)
	top = min(max(top, 0), max(len(lines)-f.h, 0))
	f.top = top
	shown := func(r int) bool {
		for i, l := range lines {
			if l.row == r && (i < top || i >= top+f.h) {
				return false
			}
		}
		return true
	}
	if shown(f.focus) {
		return nil
	}
	rows := f.rows()
	for i := top; i < min(top+f.h, len(lines)); i++ {
		if r := lines[i].row; r >= 0 && f.focusable(rows[r]) && (i == 0 || lines[i-1].row != r) && shown(r) {
			return f.moveTo(r)
		}
	}
	return nil
}

// Rows returns the form's row count at width w.
func (f *Form) Rows(w int) int { return len(f.layout(w)) }

func (f *Form) Cursor() *tea.Cursor {
	if f.cx < 0 {
		return nil
	}
	return tea.NewCursor(f.cx, f.cy)
}

// wrapWords returns text broken between words to fit width cells, and a word longer than the width is broken too. The first line keeps its
// indent, the other lines lose theirs, and the styling carries over the breaks.
func wrapWords(text string, width int) []string {
	lines := strings.Split(ansi.Wrap(text, width, ""), "\n")
	for i := 1; i < len(lines); i++ {
		lines[i] = strings.TrimLeft(lines[i], " ")
	}
	return render.Carry(lines)
}
