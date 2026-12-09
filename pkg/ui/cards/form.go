package cards

import (
	"cmp"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// Field is one form field. A form shows the label, the help, the unit, the add row's words, each choice's label and meaning and what
// Says returns as plain words (drawn, named), so a screen may fill them with stored text or with what a service said.
type Field struct {
	ID    string
	Label string
	// Help says what to enter. It shows in the form's help pane while the field has the cursor, and a choice's help shows there above the
	// meaning of the choice that the field has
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
	// Check says what is wrong with a value, empty when it is fine. The refusal shows on the value's row while it fits beside the value,
	// and otherwise the value turns the bad color and the refusal is raised as an error toast. A list field checks each typed item with it.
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
	// Intro has the lines above the fields, such as a command's usage line. The lines must not change while the form is open, because
	// every field sits under them. The request for each field goes in its Help, which shows in the help pane. A line keeps the colors
	// its screen painted and loses every other escape sequence and control character (painted), so a screen that quotes stored text in
	// a line makes that text plain itself where the text's own colors must go too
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
	// told has the refusals raised as toasts, by field id, so each refusal that does not fit beside its value is raised once
	told map[string]string
	top  int
	// w is the width at the last paint, and h is the row count of the fields' lines then, above the help pane
	w, h int
	// cx and cy are the cursor's cell at the last paint, with cx below zero when there is no cursor
	cx, cy int
	// found is the last tab's result for the focused field's path, shown in the help pane until the text changes
	found pathOffers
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
	// railed reports whether the lines ran past the rows at the last paint, beside a scrollbar, and n is the line count then. grip is the
	// scrollbar's pointer state, and side has the rows laid beside the scrollbar at the last paint.
	railed bool
	n      int
	grip   Grip
	side   render.Scrolled
	turns  *wheel.Wheel
	reveal bool
	// pane is the help pane under the fields, which shows the focused field's help and scrolls beside its own scrollbar like a list's
	// detail. placed counts the field changes, and need is the longest help's row count at a width for the fields at a count
	pane   detailPane
	placed uint64
	need   formNeed
	// introW and introN are the width and the row count that the intro first took at that width
	introW, introN int
	// status is the help pane's status row count at the last measured width
	status formStatus
}

// pathOffers is what a tab found for the focused field's path: every offer's name and the text it puts in the field after before, the
// field's text when they were found, and the offer that the last tab put in the field, -1 before any. Each tab after that puts the next
// offer in the field, so every offer is reached. It shows while shown is true, and says that nothing matches when it has no names.
type pathOffers struct {
	shown  bool
	names  []string
	texts  []string
	before string
	typed  string
	at     int
}

// line returns the offers as one line at most tw columns wide: the names from the offer in the field on, or from the first, as many as fit
// whole, two blanks apart, then the offer's place among them, or their count before a tab put one in. A name that does not fit whole
// beside the count is left out, and the offer in the field shows there in full.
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

// formNeed is the longest field help's row count, wrapped at the help pane's text width, for a width and a field count.
type formNeed struct {
	ok     bool
	w      int
	placed uint64
	n      int
}

// formKey is the state a form's layout depends on: its revision, the card change count, the width and the theme.
type formKey struct {
	rev, news uint64
	w         int
	look      look
}

// formLayout is a form's last layout, with the field ids for the refusals that did not fit beside their values.
type formLayout struct {
	ok    bool
	key   formKey
	lines []formLine
	unfit []string
}

// formShot is a form's last drawn view at its drawing height: head has every row but the help pane's status row, which status reports,
// and view adds that row for the spinner frame spin.
type formShot struct {
	ok     bool
	key    formKey
	h      int
	head   string
	status bool
	spin   int
	view   string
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
	wm.Hoverer
	wm.Animator
	wm.Waker
	Closer
} = (*Form)(nil)

// formReading is the text in the help pane's status row while a tab waits on a folder read.
const formReading = "Reading the folder..."

// reading reports whether a tab waits on a folder for the focused field's text.
func (f *Form) reading() bool {
	fd := f.field()
	return f.waiting != "" && fd != nil && f.waiting == fd.ID+"\x00"+fd.Value
}

// Animate turns the spinner while a tab waits on a folder read, and the form draws again only when the frame moved. A frame paints the
// help pane's status row again and lays out nothing.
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

// Awake keeps the frames coming while a tab waits on a folder.
func (f *Form) Awake() bool { return f.reading() }

// Closed runs when the hub reports that the form left it.
func (f *Form) Closed() tea.Cmd {
	if f.spec.Closed != nil {
		return f.spec.Closed(f)
	}
	return nil
}

// pathLook is the number of paths a tab checks to complete one, so a folder of many entries completes fast. Typing more of the name narrows
// the paths to the ones it starts.
const pathLook = 400

// Answers reports whether the form uses the action: tab completes only in a path field, and moves to the next field in any other field.
func (f *Form) Answers(id string) bool {
	if id != "form.complete" {
		return true
	}
	fd := f.field()
	return fd != nil && typed(fd.Kind) && fd.Path != PathNone
}

// complete completes the focused field's path. It puts a single match into the field, or the common start of several matches, and it shows
// their names in the help pane when that start is already typed, after which each tab puts the next match in the field. Folders are read
// off the UI loop: for a folder that is not read yet, the tab completes after the read, unless the text changed in the meantime.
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
	// A tab right after a tab that offered several paths puts the next offer in the field
	if o := &f.found; o.shown && len(o.texts) > 1 && (fd.Value == o.typed || o.at >= 0 && fd.Value == o.before+o.texts[o.at]) {
		o.at = (o.at + 1) % len(o.texts)
		f.SetValue(fd.ID, o.before+o.texts[o.at])
		return nil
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
	f.found = pathOffers{}
	if wait := fd.ID + "\x00" + fd.Value; !ready {
		// A repeated wait for the same text keeps its spinner turning from its current frame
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
	found := pathOffers{shown: true, before: before, typed: fd.Value, at: -1}
	for _, offer := range offers {
		found.names, found.texts = append(found.names, offer.Display), append(found.texts, offer.Text)
	}
	f.found = found
	return read
}

// NewForm builds a form from the spec, with the cursor on its first field. The title and the send button's word are kept as one line
// of plain words, and each intro line as its screen painted it.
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

// drawn returns text that a form shows as plain words: without escape sequences and control characters, which could restyle the screen,
// retitle the window or hide a line behind a carriage return, and without bidirectional controls and Unicode TAG characters, which show
// one text while they hold another. A form's labels, help, choices and refusals often quote stored text or what a service said.
func drawn(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// named returns text as drawn returns it with each line break folded into a space, for a site that has one row: a title, a button's
// word, a field's label and unit, a choice's label, a list item and a refusal. The spaces inside the text stay, so a label a screen
// set in columns keeps them.
func named(text string) string {
	return strings.ReplaceAll(strings.Trim(drawn(text), "\n"), "\n", " ")
}

// colored matches one color or text style sequence, the only escape sequence a line that a screen painted keeps
var colored = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// painted returns a line that a screen painted with its colors and text styles kept, and with everything else between them as drawn
// returns it, so the line can color its words and can do nothing else to the screen.
func painted(line string) string {
	if !strings.ContainsRune(line, 0x1b) {
		return drawn(line)
	}
	var b strings.Builder
	at := 0
	for _, found := range colored.FindAllStringIndex(line, -1) {
		b.WriteString(drawn(line[at:found[0]]))
		b.WriteString(line[found[0]:found[1]])
		at = found[1]
	}
	b.WriteString(drawn(line[at:]))
	return b.String()
}

// place takes the fields in, with a line editor for each typed field. Every text of a field that the form shows is kept as plain words,
// on one line where the site has one row and with its line breaks in a note, a help and a meaning. A field's value stays as given: a
// typed value goes through its editor, and a choice's or a list's value is made plain where it shows.
func (f *Form) place(fields []Field) {
	f.fields = slices.Clone(fields)
	f.edits = make([]*field.Field, len(f.fields))
	f.kept = map[string]string{}
	for i := range f.fields {
		fd := &f.fields[i]
		fd.Help, fd.Unit, fd.Adding = drawn(fd.Help), named(fd.Unit), named(fd.Adding)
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
		f.reveal = true
		return nil
	}
	cmd := f.leave()
	f.focus, f.found, f.reveal = i, pathOffers{}, true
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
			f.found = pathOffers{}
			delete(f.errs, fd.ID)
		}
	}
}

func (f *Form) Title() string { return f.spec.Title }
func (f *Form) Init() tea.Cmd { return nil }

// typedOnly reports whether every field is typed. Such a form has neither a button row nor a more options row: enter moves from field to
// field and sends from the last field.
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

// Contexts returns the form's keymap contexts: its own, then the help pane's paging keys while the focused field's help has more lines than
// the pane shows, then the focused row's keys.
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
	// A choice or a list has no text to delete, so a button empties it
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

// SetError refuses a field's value, such as a value that the caller could not save, and puts the cursor on the field. The refusal shows on
// the value's row while it fits beside the value without moving anything. A refusal that does not fit turns the value the bad color and is
// raised as an error toast, once for each refusal. The refusal clears when the value changes.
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
	// Each refusal from this send is new, so it is raised again when it does not fit beside its value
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

// itemWords returns how a list field's item reads, as one line of plain words.
// A choice's label comes first, then what Says makes, then the item itself.
func itemWords(fd Field, item string) string {
	if at := slices.IndexFunc(fd.Choices, func(c Choice) bool { return c.Value == item }); at >= 0 && fd.Choices[at].Label != "" {
		return named(fd.Choices[at].Label)
	}
	if fd.Says != nil {
		return named(fd.Says(item))
	}
	return named(item)
}

// Update takes a message. Any message may change the form's content and, through the callbacks it runs, other cards' content, except the
// pointer moving over the form or releasing, which changes nothing outside the form.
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

// act runs a form action, checking the caller's own actions first.
func (f *Form) act(id string) tea.Cmd {
	if fn, ok := f.spec.Actions[id]; ok {
		return fn(f)
	}
	// The help pane's paging keys scroll the help and leave the fields unchanged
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

// click places the cursor on the row painted at line y, and a second click changes the row. A click on the scrollbar pages or jumps, and a
// click on the help pane pages or grabs the pane's scrollbar. The rule between the fields and the pane ignores clicks.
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

// formLine is one painted form line and its row, -1 for the intro and gaps.
type formLine struct {
	text string
	row  int
	// cursor is the cursor's column on a typed field, -1 when there is no cursor
	cursor int
	// lit reports whether the line is highlighted, which makes it as wide as a highlighted row instead of ending at the last text column
	lit bool
}

// valueLeast is the narrowest value beside a label, and labelLeast is the narrowest label column before its labels wrap.
const valueLeast, labelLeast = 8, 8

// choiceOpen and choiceClose are the marks around a focused choice's or list's words, pointing at the keys that change it.
const choiceOpen, choiceClose = "‹ ", " ›"

// columns returns the form's columns in text tw columns wide. Side by side, the label column is as wide as the widest label, shown or behind
// the more options row, so the values hold still when that row opens, less the room that a value needs beside it, and a longer label wraps
// in it. The values start a column gap after it. A text too narrow for the narrowest label and value side by side stacks each value under
// its label instead, where the values start after the room for a focused choice's opening mark, the room that the column gap gives that
// mark side by side. A text too narrow even for that room and a value with its closing mark starts the values at the text column, and the
// values then show without the marks.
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

// layout returns every form line at width w, laid out again only when the form changed, a card took a message or the theme changed.
func (f *Form) layout(w int) []formLine {
	key := f.key(w)
	if f.laid.ok && f.laid.key == key {
		return f.laid.lines
	}
	lines, unfit := f.lay(w)
	f.laid = formLayout{ok: true, key: key, lines: lines, unfit: unfit}
	return lines
}

// lay returns every form line in a pane w columns wide, and the field ids for the refusals that do not fit beside their values. The
// intro, the labels and the notes start at the text column, and every value starts at the value column after the labels, or under its
// label in a pane too narrow for both side by side. The cursor's mark sits in the mark column, and the focused field's rows are lit as wide
// as a highlighted row. Blocks are a gap apart: the intro, a note, the send button, and a field with its unit under its value. Nothing else
// shows under a field: the help, a choice's meaning and what a tab found show in the help pane, so a field's rows depend only on its label
// and its value, and nothing moves when the cursor moves. The scrollbar's rail at the right stays clear whether or not a scrollbar shows,
// so nothing moves when one comes and goes.
func (f *Form) lay(w int) ([]formLine, []string) {
	t := f.env.Theme
	tw, hw := textWidth(w), lineWidth(w)
	blank := formLine{row: -1, cursor: -1}
	var out []formLine
	var unfit []string
	// gapped reports whether the lines end in a gap or there are no lines yet, so a block that needs a gap before it adds one only once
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
	// The intro keeps its largest row count at this width, so nothing under it moves up while the form is open, and every intro line
	// shows whole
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
	// owed reports whether the row before left lines under it, so the next row starts after a gap
	owed := false
	for i, r := range f.rows() {
		focused := i == f.focus
		mark := leadPad
		if focused {
			mark = markLead(t.Glyphs.Cursor, func(s string) string { return render.Paint(accent, s) })
		}
		// first returns one line for a row without a value column, such as a button row or the more options row, lit while the row has the cursor
		first := func(text string) formLine {
			if focused {
				text = render.Paint(lit, padRight(text, hw))
			}
			return formLine{text: text, row: i, cursor: -1, lit: focused}
		}
		// button adds a button's rows at the value column, with the cursor's mark on the first row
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
		// A number's unit follows the value on its first row while it leaves the value its narrowest width, and goes under the value
		// otherwise, at every width the same way, so the unit never moves anything. A refusal follows the value on its first row only while
		// it leaves the value its narrowest width and the value's row count without it, so nothing below moves. A refusal that does
		// not fit paints the value in the bad color instead and is raised as a toast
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
		// row returns one line of the field, lit while the field has the cursor and the line shows its label or its value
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
		// The gap before the value ends in the opening mark on the value's first row. A value that shows selected has its box's blank in
		// the gap's last column on every value row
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

// helpLines returns a field's lines in the help pane: its help, then for a choice the meaning of the choice it has, a gap apart. Notes
// have no help.
func (f *Form) helpLines(fd Field) []string {
	return f.helpWith(fd, choiceAt(&fd))
}

// helpWith returns a field's lines in the help pane while it has choice c, -1 for a value that no choice has.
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

// statused reports whether the help pane keeps rows for a typed path field's state: the spinner while a tab reads a folder, and the
// names that a tab found. A form without a typed path field does not keep those rows.
func (f *Form) statused() bool {
	return slices.ContainsFunc(f.fields, func(fd Field) bool { return typed(fd.Kind) && fd.Path != PathNone })
}

// statusRows returns the help pane's row count for a typed path field's state in a pane w columns wide: its longest text's row count at
// the text width, so the state shows in full and the rows above it never move. The names that a tab found fit one row with their count,
// which shows alone where no name fits whole beside it. A form without a typed path field has no status rows.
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

// formStatus is the help pane's status row count for a text width and a theme.
type formStatus struct {
	ok   bool
	tw   int
	look theme.ID
	n    int
}

// needed returns the longest field help's row count, for the fields shown and behind the more options row, wrapped at the help pane's
// text width in a pane w columns wide. A choice counts its help with the meaning of each of its choices. It is measured again only for
// another width or after the fields changed.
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

// paneRows returns the help pane's rows in a form w columns wide and h rows tall: the rows for the help, which are the longest help's row
// count up to the limits that a list's detail pane has, so the fields hold still while the cursor moves, and the status row for a typed
// path field. A form without help or a path field has no pane.
func (f *Form) paneRows(w, h int) (help, status int) {
	status = f.statusRows(w)
	if need := f.needed(w); need > 0 {
		help = min(need, detailRows, max(h/2, 1))
	}
	return help, status
}

// statusRow returns the help pane's status rows in a pane w columns wide, wrapped to the text width: the spinner while a tab reads a folder
// for the focused field, the names that a tab found, or blank rows.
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

// buttonPad is the number of blank columns inside a button's box on each side of its label.
const buttonPad = 1

// button returns a button's rows, at most vw columns wide: its label in its colors, lit in the accent while it has the cursor, with a blank
// inside the box before and after the label. A label too long for one row wraps inside the box, and the box's rows all take the widest
// row's width, so the box stays one block. A value column too narrow for the box's blanks and a wide character shows the label without a
// box.
func (f *Form) button(label string, focused bool, vw int) []string {
	t := f.env.Theme
	style := lipgloss.NewStyle().Foreground(t.On(t.SteelBright)).Background(t.SteelBright)
	if focused {
		style = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Accent).Bold(true)
	}
	if vw-2*buttonPad < textLeast {
		// A value column too narrow for the box's blanks and a wide character shows the label without a box, in the button's color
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

// selectedStyle returns the selected look: a typed value's look while the next key replaces it.
func selectedStyle(t theme.Theme) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice)
}

// selectedBlank returns a blank in the selected look, which a selected value's box starts with in the gap before the value.
func selectedBlank(t theme.Theme) string { return selectedStyle(t).Render(" ") }

// dimLines dims text line by line, so each line of a multi-line help keeps its color after a split.
func dimLines(text string, t theme.Theme) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = render.Dim(line, t)
	}
	return strings.Join(lines, "\n")
}

// valueCells returns a field's value in rows at most cw columns wide, wrapped so it reads in full, with the same rows whether or not the
// field has the cursor, after a gap gapW columns wide. A focused choice or list shows its marks around its words while the gap has room
// for the opening mark and the rows for the closing mark: before is the mark for the gap before the value, and the last row ends in the
// other mark. A typed field wraps one column short, leaving the caret a cell at the end of a full row, while that leaves a wide character
// room. Its text that the next key replaces shows in a box from the gap's last column, which before then has, over the caret's column,
// so the box has a blank inside it on each side, and a gap or a value too narrow for those blanks shows the text in the selected color
// without a box. A focused typed field also returns the caret's column and row, and other fields return a negative column. A bad value,
// refused by a reason that does not fit beside it, is painted in the bad color.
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
		// Both answers keep the row count of the longer one, so flipping the switch moves nothing under it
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

// editOf returns the line editor for the field with the id, nil when the field is not typed.
func (f *Form) editOf(id string) *field.Field {
	for i, fd := range f.fields {
		if fd.ID == id {
			return f.edits[i]
		}
	}
	return nil
}

// View returns the visible lines over the help pane, drawn again only when the form changed, a card took a message, or the size or the
// theme changed. A frame that only turns the spinner in the help pane's status row paints that row again and keeps the rest, and a frame
// that only moves a spinner beside the form draws nothing in the form.
func (f *Form) View(w, h int) string {
	if narrow(w) {
		// A pane too narrow for text forgets the last paint's rows, so no click, grab or cursor lands on a field that is not drawn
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

// draw returns the visible lines at the size, keeping the focused field's rows visible, beside a scrollbar while the lines run past their
// rows, then under a rule the help pane with the focused field's help, beside its own scrollbar while the help runs past its rows. It
// reports whether the pane's status row follows, which View paints. A pane without room for a row of fields above it shows neither the
// pane nor its rule. A refusal that does not fit beside its value is raised as an error toast here, once, at the painted width.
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

// tell raises each refusal that does not fit beside its value as an error toast, once for each refusal, with the field's label before it.
// A refusal that cleared, or that another refusal replaced, is forgotten, so that field's next refusal is raised again.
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

// rail returns the scrollbar beside the form's lines while they run past its rows, lit where the pointer is on it.
func (f *Form) rail() Scrollbar {
	return f.grip.On(Scrollbar{Height: f.h, Total: f.n, Offset: f.top, Visible: f.h})
}

// onRail reports whether the cell lies on the scrollbar's rail beside the fields while they run past the rows.
func (f *Form) onRail(x, y int) bool { return f.railed && x >= f.w-space.Rail && y >= 0 && y < f.h }

// Grabs reports whether a press at the cell grabs the thumb on the scrollbar beside the fields or beside the help.
func (f *Form) Grabs(x, y int) bool {
	if f.onRail(x, y) && f.rail().OnTrack(y) {
		return true
	}
	return f.pane.grabs(x, y, f.w, f.env)
}

// Hover lights the part of a scrollbar under the pointer, beside the fields or beside the help, and reports whether the lit part changed.
func (f *Form) Hover(x, y int) bool {
	rows := f.grip.Hover(f.rail(), y, x >= 0 && f.onRail(x, y))
	help := f.pane.hover(x, y, f.w, f.env)
	if rows || help {
		f.rev++
		return true
	}
	return false
}

// Wheels reports whether a wheel turn at the cell scrolls an overflowing form pane: the fields or the help pane.
func (f *Form) Wheels(x, y int) bool {
	return f.railed && y >= 0 && y < f.h || f.pane.overflows() && f.pane.covers(y)
}

// railClick pages the lines for a click on a scrollbar cap and grabs the thumb for a click on its track.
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

// scrollTo shows the lines from top on without forcefully resetting focus.
func (f *Form) scrollTo(top int) tea.Cmd {
	lines := f.layout(f.w)
	f.top = min(max(top, 0), max(len(lines)-f.h, 0))
	f.reveal = false
	return nil
}

// Rows returns the form's row count at width w: its lines, then the help pane under its rule, as tall as the longest help up to a list's
// detail limit, with the status row for a typed path field.
func (f *Form) Rows(w int) int {
	n := len(f.layout(w))
	if help, status := f.paneRows(w, 2*detailRows); help+status > 0 {
		n += ruled + help + status
	}
	return n
}

// Cursor returns the terminal cursor at the caret in the focused typed field, and none while no typed field has the cursor or the field's
// caret row is out of view.
func (f *Form) Cursor() *tea.Cursor {
	if f.cx < 0 {
		return nil
	}
	return tea.NewCursor(f.cx, f.cy)
}

// wrapWords returns text broken between words to fit width cells, and a word longer than the width is broken too. The first line keeps its
// indent, the other lines lose theirs, and the styling carries over the breaks. Tabs become blanks first, because a tab has no width until
// the terminal draws it.
func wrapWords(text string, width int) []string {
	lines := strings.Split(ansi.Wrap(render.Untab(text), width, ""), "\n")
	for i := 1; i < len(lines); i++ {
		lines[i] = strings.TrimLeft(lines[i], " ")
	}
	return render.Carry(lines)
}
