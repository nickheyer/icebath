package cards

import (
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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts of a form: the keys of every row, of a row typed into and of a row picked from
const (
	FormContext     = "form"
	FormTextContext = "form.text"
	FormPickContext = "form.pick"
)

// Keys of forms, registered with the hub keys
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

// Kind of value a form field holds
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
	// One of a set of choices
	FieldChoice
	// Line of text that takes no answer
	FieldNote
	// Button that runs something of the caller's when pressed
	FieldButton
	// FieldList is a list of items, changed in an editor over the form.
	// Items from a known set are ticked, and any other item is typed.
	// Its value is what ItemsValue makes, and ItemsOf reads it.
	FieldList
)

// One choice of a field, the value sent and the words shown
type Choice struct {
	Value   string
	Label   string
	Meaning string
}

// One field of a form
type Field struct {
	ID    string
	Label string
	// One line shown under the field while it has the cursor
	Help string
	Kind FieldKind
	// Text of the field, the value of a choice, true or false for a switch
	Value    string
	Choices  []Choice
	Required bool
	// Unset lets a choice be left without a value, which the empty key does.
	Unset bool
	// Unit is the unit a number or a length of time is typed in, shown dim after the field.
	Unit string
	// Kept behind the more options row until it is opened
	More bool
	// A choice made in the picker of the caller whatever the number of choices, such as one that ticks several values
	Picked bool
	// What a choice shows for a value none of its choices has, the value itself when nil
	Says func(value string) string
	// The text it opens with is selected, so the first key typed replaces it and a key that moves the cursor keeps it
	Select bool
	// Check says what is wrong with a value, empty when it is fine.
	// A list field checks each typed item with it.
	Check func(value string) string
	// Ordered lets a list's items move up and down.
	// Adding is what a list's add row says, such as "Add a skill".
	Ordered bool
	Adding  string
	// A path of this computer of that kind, which tab completes, the last one of text that names several as PATH separates its folders;
	// none for text that is no path
	Path PathKind
	// Folder a relative path typed into the field is read in, and completed from, such as the one a session works in. The terminal's when
	// empty
	Base string
}

// Form a caller describes: its fields, what sending it does and any keys of its own
type FormSpec struct {
	Title string
	// Lines above the fields, such as the usage line of a command
	Intro  []string
	Fields []Field
	// Word on the button that sends the form
	Submit string
	// Handed the values by field id once every field checks out
	Done func(f *Form, values map[string]string) tea.Cmd
	// Runs on the cancel key, nil closing nothing on its own
	Cancel func(f *Form) tea.Cmd
	// Runs once the form leaves its hub, sent or not, such as to stop waiting for an answer that can no longer come
	Closed func(f *Form) tea.Cmd
	// Opens a long list of choices in a picker of the caller's, nil cycling through them in place
	Pick func(f *Form, field Field) tea.Cmd
	// Runs once a field's answer is given: a switch flipped, a choice made, or text kept as the cursor leaves the field
	Changed func(f *Form, field Field) tea.Cmd
	// Runs a button field when it is pressed
	Press func(f *Form, field Field) tea.Cmd
	// Item returns how the caller asks for a list field's item, such as with a picker.
	// A nil asker has the item typed.
	Item func(f *Form, field Field) func(heading, was string, done func(item string) tea.Cmd) tea.Cmd
	// Keymap context of the form's own actions and those actions by id
	Context string
	Actions map[string]func(f *Form) tea.Cmd
	// Buttons for the form's own actions
	Hints []wm.Hint
}

// Row of a form: a field, the row that shows the fields kept back, or the send button
type formRow struct {
	field  int
	more   bool
	submit bool
}

// Card of fields typed into or picked from, checked and sent with one key
type Form struct {
	env    *Env
	spec   FormSpec
	fields []Field
	// Line editor of each field typed into, nil for the others
	edits []*field.Field
	// Text of each field typed into as last handed to Changed
	kept  map[string]string
	focus int
	more  bool
	busy  bool
	errs  map[string]string
	top   int
	w, h  int
	// Cell of the cursor at the last paint, x below zero for none
	cx, cy int
	// What the last tab found for the path in the field under the cursor, said under it until the text changes
	found string
	// Folders read for completing paths, the field and text a tab waits on a folder for, empty for none, when that wait began and the frame
	// of the spinner beside it last drawn
	paths   Folders
	waiting string
	since   time.Time
	spun    int
	// Revision of what the form holds, moving with every message it takes and every change made to it, and its lines and view as last
	// laid out and drawn
	rev   uint64
	laid  formLayout
	drawn formShot
	// Whether the lines ran past the rows at the last paint, so its last two columns went to a scrollbar, the width that was at and the
	// width the lines were laid out at, the lines there were, one past the row of the thumb held through a drag, and the rows as last
	// laid beside the bar
	railed    bool
	railW, lw int
	n, held   int
	side      render.Scrolled
}

// What the lines of a form were laid out for: its revision, the count of changes of what cards show, the width and the theme
type formKey struct {
	rev, news uint64
	w         int
	look      look
}

// Lines of a form as last laid out
type formLayout struct {
	ok    bool
	key   formKey
	lines []formLine
}

// View of a form as last drawn, at the height it was drawn at
type formShot struct {
	ok   bool
	key  formKey
	h    int
	view string
}

// What the form is laid out and drawn for now
func (f *Form) key(w int) formKey {
	return formKey{rev: f.rev, news: news.Load(), w: w, look: lookOf(f.env.Theme)}
}

// Window manager interfaces the form answers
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

// Words said under a field whose tab waits on a folder being read
const formReading = "Reading the folder..."

// Whether a tab waits on a folder for the text in the field under the cursor
func (f *Form) reading() bool {
	fd := f.field()
	return f.waiting != "" && fd != nil && f.waiting == fd.ID+"\x00"+fd.Value
}

// Turns the spinner beside a folder a tab waits on, the form drawn again only for a frame that moved it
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

// Keeps the frames coming while a tab waits on a folder
func (f *Form) Awake() bool { return f.reading() }

// Told by the hub that the form left it
func (f *Form) Closed() tea.Cmd {
	if f.spec.Closed != nil {
		return f.spec.Closed(f)
	}
	return nil
}

// Paths a tab looks at to complete one, and how many of them it names under the field
const pathLook, pathNamed = 400, 12

// Whether the form has a use for the action: tab completes only in a field that holds a path, and goes on to the next field in any other
func (f *Form) Answers(id string) bool {
	if id != "form.complete" {
		return true
	}
	fd := f.field()
	return fd != nil && typed(fd.Kind) && fd.Path != PathNone
}

// Completes the path in the field under the cursor: one that fits is written in, several write in what they all start with, and when
// that is all typed already their names are said under the field. The folders are read off the UI loop: a folder not read yet has the tab
// complete once it is, unless the text changed meanwhile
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
	// Text that is no one path but names several, as PATH separates its folders, has its last one completed, those before it staying as
	// they are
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
		// A wait for the text already waited on keeps its spinner turning where it was
		if f.waiting != wait {
			f.since = time.Now()
		}
		f.waiting = wait
		return read
	}
	f.waiting = ""
	switch len(offers) {
	case 0:
		f.found = lang.T("Nothing here starts with that.")
		return read
	case 1:
		f.SetValue(fd.ID, before+offers[0].Text)
		return read
	}
	common := offers[0].Text
	for _, offer := range offers[1:] {
		// Cut letter by letter, never inside one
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

// Builds a form from the spec, the cursor on its first field
func NewForm(env *Env, spec FormSpec) *Form {
	f := &Form{env: env, spec: spec, errs: map[string]string{}, cx: -1}
	f.place(spec.Fields)
	f.focus = f.next(-1, 1)
	return f
}

// Takes the fields in, each typed field with its own line editor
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

// Replaces the fields, such as when an answer shows or hides others, the cursor staying on the field it was on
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

// Sets a field's value and hands it to Changed, as a choice made in a picker of the caller's
func (f *Form) Commit(id, value string) tea.Cmd {
	f.SetValue(id, value)
	for _, fd := range f.fields {
		if fd.ID == id {
			return f.changed(fd)
		}
	}
	return nil
}

// Hands an answer to Changed
func (f *Form) changed(fd Field) tea.Cmd {
	if typed(fd.Kind) {
		f.kept[fd.ID] = fd.Value
	}
	if f.spec.Changed == nil {
		return nil
	}
	return f.spec.Changed(f, fd)
}

// Hands the text of the field under the cursor to Changed when it differs from the text last handed on
func (f *Form) leave() tea.Cmd {
	if fd := f.field(); fd != nil && typed(fd.Kind) && f.kept[fd.ID] != fd.Value {
		return f.changed(*fd)
	}
	return nil
}

// Moves the cursor to row i, keeping the text of the field it leaves
func (f *Form) moveTo(i int) tea.Cmd {
	if i == f.focus {
		return nil
	}
	cmd := f.leave()
	f.focus, f.found = i, ""
	return cmd
}

// Line editor of the field under the cursor, nil when it is not typed into
func (f *Form) edit() *field.Field {
	if r := f.row(); r.field >= 0 {
		return f.edits[r.field]
	}
	return nil
}

// Copies the text of the field under the cursor out of its editor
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

// Whether every field is typed into, a form that then has no row of buttons and no row of fields kept back: enter goes from field to
// field and sends from the last, and each field shows its help under it always
func (f *Form) typedOnly() bool {
	return len(f.fields) > 0 && !slices.ContainsFunc(f.fields, func(fd Field) bool { return !typed(fd.Kind) })
}

// Rows in view order, the fields kept back shown only once opened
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

// Whether a row takes the cursor, notes being read only
func (f *Form) focusable(r formRow) bool { return r.field < 0 || f.fields[r.field].Kind != FieldNote }

// Index of the next row from i in direction d that takes the cursor, i when none does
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

// Row under the cursor
func (f *Form) row() formRow {
	rows := f.rows()
	f.focus = min(max(f.focus, 0), len(rows)-1)
	return rows[f.focus]
}

// Field under the cursor, nil on the more and send rows
func (f *Form) field() *Field {
	if r := f.row(); r.field >= 0 {
		return &f.fields[r.field]
	}
	return nil
}

// Reports whether a field is typed into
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

// Whether the row in hand is the last that takes the cursor, where enter sends a form of typed fields
func (f *Form) last() bool { return f.next(f.focus, 1) == f.focus }

// Buttons of the form: what enter does on the row in hand, sending the form when enter does something else, then the form's own. A form
// of typed fields names only what enter does, going on to the next field or sending from the last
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
	// A choice or a list has no text to delete, so its button says which key empties it
	if fd := f.field(); fd != nil && (fd.Kind == FieldChoice || fd.Kind == FieldList) && emptiable(fd) {
		hints = append(hints, wm.Hint{Action: "form.empty"})
	}
	return append(hints, f.spec.Hints...)
}

// Value of a field by id, empty for an unknown one
func (f *Form) Value(id string) string {
	for _, fd := range f.fields {
		if fd.ID == id {
			return fd.Value
		}
	}
	return ""
}

// Sets the value of a field by id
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

// Shows what is wrong with a field under it, such as a refusal of the value, and puts the cursor on it
func (f *Form) SetError(id, text string) {
	f.rev++
	f.errs[id] = text
	for i, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].ID == id {
			f.focus = i
		}
	}
}

// Ignores sending while the caller waits on the last one
func (f *Form) SetBusy(on bool) { f.busy = on }

// Values of every field by id
func (f *Form) Values() map[string]string {
	out := make(map[string]string, len(f.fields))
	for _, fd := range f.fields {
		if fd.Kind != FieldNote && fd.Kind != FieldButton {
			out[fd.ID] = fd.Value
		}
	}
	return out
}

// Checks every field and hands the values on, the cursor going to the first field that is wrong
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

// Index of the choice holding the field's value, -1 for none
func choiceAt(fd *Field) int {
	return slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == fd.Value })
}

// Moves a choice field by d choices, wrapping round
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

// Choices a field cycles through in place before a picker opens for them
const pickAbove = 8

// Changes the row under the cursor: a switch flips, a choice moves on or opens its picker, the more row opens and the button sends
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

// Takes a message, every one of which may change what the form holds and, through the callbacks it runs, what other cards show, but the
// pointer passing over it or letting go, which changes nothing outside the form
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
		// A tab that waited on a folder completes now, unless the text it was for changed meanwhile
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
		// A typed letter jumps to the next choice whose words start with it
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

// Carries out a form action, the caller's own first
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

// Places the cursor on the row painted at line y, a second click changing it, or pages and jumps for a click on the scrollbar
func (f *Form) click(x, y int) tea.Cmd {
	if f.railed && x >= f.w-2 && y >= 0 && y < f.h {
		return f.railClick(y)
	}
	lines := f.layout(f.lw)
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

// One painted line of a form and the row it belongs to, -1 for the intro and gaps
type formLine struct {
	text string
	row  int
	// Column of the cursor on a field typed into, -1 for none
	cursor int
}

// Width of the label column: the widest label shown
func (f *Form) labelWidth(w int) int {
	n := 0
	for _, r := range f.rows() {
		if r.field >= 0 && f.fields[r.field].Kind != FieldButton && f.fields[r.field].Kind != FieldNote {
			n = max(n, ansi.StringWidth(f.fields[r.field].Label)+2)
		}
	}
	// A label is never cut: its column is as wide as the longest, short of the room a value needs beside it
	return min(n, max(w-12, 12))
}

// Every line of the form at width w, laid out again only once the form changed, a card took a message or the theme changed
func (f *Form) layout(w int) []formLine {
	key := f.key(w)
	if f.laid.ok && f.laid.key == key {
		return f.laid.lines
	}
	lines := f.lay(w)
	f.laid = formLayout{ok: true, key: key, lines: lines}
	return lines
}

// Every line of the form at width w as it stands
func (f *Form) lay(w int) []formLine {
	t := f.env.Theme
	var out []formLine
	for _, line := range f.spec.Intro {
		for _, part := range wrapWords(line, max(w-2, 8)) {
			out = append(out, formLine{text: " " + render.Dim(part, t), row: -1, cursor: -1})
		}
	}
	if len(out) > 0 {
		out = append(out, formLine{row: -1, cursor: -1})
	}
	lw := f.labelWidth(w)
	vw := max(w-lw-5, 8)
	only := f.typedOnly()
	for i, r := range f.rows() {
		focused := i == f.focus
		mark := "  "
		if focused {
			mark = render.Paint(lipgloss.NewStyle().Foreground(t.Accent), "▍ ")
		}
		switch {
		case r.submit:
			label := " " + f.spec.Submit + " "
			if f.spec.Submit == "" {
				label = " " + lang.T("Done") + " "
			}
			style := lipgloss.NewStyle().Foreground(t.On(t.SteelBright)).Background(t.SteelBright)
			if focused {
				style = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Accent).Bold(true)
			}
			out = append(out, formLine{row: -1, cursor: -1}, formLine{text: mark + strings.Repeat(" ", lw+1) + render.Paint(style, label), row: i, cursor: -1})
			continue
		case r.more:
			word := lang.T("▸ More options")
			if f.more {
				word = lang.T("▾ Fewer options")
			}
			out = append(out, formLine{text: mark + render.Dim(word, t), row: i, cursor: -1})
			continue
		}
		fd := f.fields[r.field]
		if fd.Kind == FieldNote {
			for _, part := range wrapWords(fd.Label, max(w-4, 8)) {
				out = append(out, formLine{text: "  " + render.Dim(part, t), row: i, cursor: -1})
			}
			continue
		}
		if fd.Kind == FieldButton {
			style := lipgloss.NewStyle().Foreground(t.On(t.SteelBright)).Background(t.SteelBright)
			if focused {
				style = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Accent).Bold(true)
			}
			out = append(out, formLine{text: mark + strings.Repeat(" ", lw+1) + render.Paint(style, " "+fd.Label+" "), row: i, cursor: -1})
			if focused && fd.Help != "" {
				for _, part := range wrapWords(fd.Help, vw) {
					out = append(out, formLine{text: strings.Repeat(" ", lw+3) + render.Dim(part, t), row: i, cursor: -1})
				}
			}
			continue
		}
		label := padRight(render.Truncate(fd.Label, lw, t), lw)
		if focused {
			label = render.Paint(lipgloss.NewStyle().Foreground(t.Text).Bold(true), label)
		} else {
			label = render.Dim(label, t)
		}
		if only && i > 0 {
			out = append(out, formLine{row: -1, cursor: -1})
		}
		// After the value on its own row, so nothing below it moves: the unit a number is typed in, then why the value was refused
		tail := ""
		if fd.Unit != "" {
			tail += " " + render.Dim(fd.Unit, t)
		}
		if refused := f.errs[fd.ID]; refused != "" {
			tail += " " + render.Bad(refused, t)
		}
		cw := max(vw-ansi.StringWidth(ansi.Strip(tail)), 8)
		value, cursor := f.valueCell(fd, cw, focused)
		if tail != "" {
			value = padRight(value, cw)
		}
		line := formLine{text: mark + label + " " + value + tail, row: i, cursor: -1}
		if cursor >= 0 {
			line.cursor = 2 + lw + 1 + cursor
		}
		out = append(out, line)
		under := ""
		switch {
		case only:
			// A form of typed fields says under every field what to type there, always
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
			under = strings.Join(said, "\n")
		case focused && f.reading():
			under = Spinning(lang.T(formReading), f.since, t)
			if fd.Help != "" {
				under += "\n" + dimLines(fd.Help, t)
			}
		case focused && fd.Kind == FieldChoice:
			if c := choiceAt(&fd); c >= 0 && fd.Choices[c].Meaning != "" {
				under = render.Dim(fd.Choices[c].Meaning, t)
			} else if fd.Help != "" {
				under = dimLines(fd.Help, t)
			}
		case focused && f.found != "":
			under = render.Warm(f.found, t)
			if fd.Help != "" {
				under += "\n" + dimLines(fd.Help, t)
			}
		case focused && fd.Help != "":
			under = dimLines(fd.Help, t)
		}
		for _, said := range strings.Split(under, "\n") {
			if said == "" {
				continue
			}
			for _, part := range wrapWords(said, vw) {
				out = append(out, formLine{text: strings.Repeat(" ", lw+3) + part, row: i, cursor: -1})
			}
		}
	}
	return out
}

// Text dimmed line by line, so each line of a help of several lines keeps its color once it is split
func dimLines(text string, t theme.Theme) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = render.Dim(line, t)
	}
	return strings.Join(lines, "\n")
}

// Value of a field as one cell vw wide, lit while it has the cursor, with the cursor column inside it for a field typed into
func (f *Form) valueCell(fd Field, vw int, focused bool) (string, int) {
	t := f.env.Theme
	switch fd.Kind {
	case FieldBool:
		box := "[ ] " + lang.T("No")
		if fd.Value == "true" {
			box = "[x] " + lang.T("Yes")
		}
		if focused {
			return render.Paint(lipgloss.NewStyle().Foreground(t.Accent), box), -1
		}
		return box, -1
	case FieldChoice:
		label := fd.Value
		if c := choiceAt(&fd); c >= 0 {
			label = fd.Choices[c].Label
		} else if fd.Says != nil && label != "" {
			label = fd.Says(label)
		}
		if focused {
			return render.Paint(lipgloss.NewStyle().Foreground(t.Accent), "‹ ") + label + render.Paint(lipgloss.NewStyle().Foreground(t.Accent), " ›"), -1
		}
		return label, -1
	case FieldList:
		items := ItemsOf(fd.Value)
		said := make([]string, len(items))
		for i, item := range items {
			said[i] = itemWords(fd, item)
		}
		label := render.Truncate(strings.Join(said, ", "), max(vw-4, 1), t)
		if focused {
			return render.Paint(lipgloss.NewStyle().Foreground(t.Accent), "‹ ") + label + render.Paint(lipgloss.NewStyle().Foreground(t.Accent), " ›"), -1
		}
		return label, -1
	}
	text := fd.Value
	if fd.Kind == FieldSecret {
		text = strings.Repeat("•", len([]rune(text)))
	}
	// A field shows what was typed into it and nothing else
	if !focused {
		return render.Truncate(text, vw, t), -1
	}
	cell, cursor, selected := text, ansi.StringWidth(text), false
	if e := f.editOf(fd.ID); e != nil {
		cell, cursor = e.Line(vw - 1)
		selected = e.Whole()
	}
	pad := strings.Repeat(" ", max(vw-ansi.StringWidth(ansi.Strip(cell)), 0))
	box := lipgloss.NewStyle().Background(t.Ghost)
	if selected {
		// Text the next key replaces shows as a selection does
		return lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Render(ansi.Strip(cell)) + box.Render(pad), cursor
	}
	return render.Paint(box, cell+pad), cursor
}

// Line editor of the field with the id, nil when it is not typed into
func (f *Form) editOf(id string) *field.Field {
	for i, fd := range f.fields {
		if fd.ID == id {
			return f.edits[i]
		}
	}
	return nil
}

// The lines in view, drawn again only once the form changed, a card took a message, the size or the theme changed: a frame that only moves
// a spinner beside the form draws nothing of it
func (f *Form) View(w, h int) string {
	key := f.key(w)
	if d := &f.drawn; d.ok && d.key == key && d.h == h {
		return d.view
	}
	view := f.draw(w, h)
	f.drawn = formShot{ok: true, key: key, h: h, view: view}
	return view
}

// The lines in view at the size, the rows of the field under the cursor kept in view
func (f *Form) draw(w, h int) string {
	f.w, f.h = w, h
	// The lines are laid out at the width they took the last time the form was this wide, short of a scrollbar while they run past the
	// rows, and again at the other width only once that changed
	lw := w
	if f.railed && f.railW == w {
		lw = w - 2
	}
	lines := f.layout(lw)
	if railed := w >= ScrollbarWidth && h > 0 && len(lines) > h; railed != (lw < w) {
		lw = w
		if railed {
			lw = w - 2
		}
		lines = f.layout(lw)
	}
	f.railed, f.railW, f.lw, f.n = lw < w, w, lw, len(lines)
	if !f.railed {
		f.held = 0
	}
	// The rows of the field under the cursor stay in view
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
		out = append(out, render.Fit(lines[i].text, lw, f.env.Theme))
	}
	for len(out) < h {
		out = append(out, "")
	}
	if f.railed {
		out = f.side.Lay(f.rail(), out, w, f.env.Theme)
	}
	return strings.Join(out, "\n")
}

// Scrollbar beside the lines of a form taller than its rows
func (f *Form) rail() Scrollbar {
	return Scrollbar{Height: f.h, Total: f.n, Offset: f.top, Visible: f.h}
}

// Reports whether a press at the cell takes hold of the thumb of the scrollbar
func (f *Form) Grabs(x, y int) bool {
	return f.railed && x >= f.w-2 && f.rail().OnTrack(y)
}

// Pages the lines for a click on a cap of the scrollbar and takes hold of the thumb for one on its track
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

// Shows the lines from top on, the cursor going to the first field that starts in view when the field it is on goes out of view, as a
// click or drag on the scrollbar asks
func (f *Form) scrollTo(top int) tea.Cmd {
	lines := f.layout(f.lw)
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

// Rows the form fills at the width, its lines laid out at the width the last paint at this width gave them, short of a scrollbar it took
func (f *Form) Rows(w int) int {
	lw := w
	if f.railed && f.railW == w {
		lw = w - 2
	}
	return len(f.layout(lw))
}

func (f *Form) Cursor() *tea.Cursor {
	if f.cx < 0 {
		return nil
	}
	return tea.NewCursor(f.cx, f.cy)
}

// Lines of text broken between words to fit width cells, a word longer than the width cut, the first line keeping its indent and the
// rest led by none
func wrapWords(text string, width int) []string {
	lines := strings.Split(ansi.Wrap(text, width, ""), "\n")
	for i := 1; i < len(lines); i++ {
		lines[i] = strings.TrimLeft(lines[i], " ")
	}
	return lines
}
