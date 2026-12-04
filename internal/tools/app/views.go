package app

import (
	"context"
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// How a window shows the calls of one tool, for a tool whose arguments and text are not the best way to read it
type View struct {
	// Tool shown this way, by name, or the view the tools of one kind name as theirs, such as those of MCP servers
	Tool string
	// Line next to the tool's title in place of its subject argument. Empty keeps the subject
	Line func(call Call) string
	// What the result is shown as in place of its text. nil keeps the text
	Result func(call Call, width int, theme theme.Theme) *Shown
	// Result shows failed calls too, such as a command's output with how it exited. The failure of a call of any other view reads as the
	// sentence Failure makes of it
	Fails bool
	// Only the newest call of the tool in a reply shows its result, the others their line alone: for a tool whose every result holds all
	// it keeps, such as a task list
	Latest bool
	// Settings the view reads, by key, which a window hands it in Call.Settings as they change
	Settings []string
	// How many tasks of its list a call of a tool that keeps one leaves done, and of how many. false for a call that tells none
	Tasks func(call Call) (done, total int, ok bool)
}

// Call of a tool as a window has it
type Call struct {
	Arguments string
	// Text of the result, empty while the call runs: as the tool returned it, out of the block outside content is handed the model in, and
	// with the notes the agent added after it, which Decode reads past
	Result string
	Failed bool
	// The reply the call is part of has ended
	Ended bool
	// What the user is shown of the result in place of its text, such as the change a write made. Empty when the text is all there is
	Display string
	// Values of the settings the view reads, by key, as YAML
	Settings map[string]string
}

// Result shown as rows under a head that folds them
type Shown struct {
	Head string
	// Head while the rows are folded, Head when empty
	Folded string
	Rows   []string
	// The rows show until the user folds them
	Open bool
	// Pictures among the rows, each drawn before the row it names by the window through the kit's picture element, as its terminal draws
	// pictures and Images asks. None for rows of text alone
	Pictures []*Picture
}

// Picture of a result and the row it is drawn before
type Picture struct {
	// Small copy of it as PNG or JPEG bytes, and the file of it at full size, which only a window on the machine that made it can read
	Data []byte
	Path string
	// The same as base64 text in place of Data, for a picture handed as text: its bytes are decoded off the UI loop, as a picture is laid out
	Encoded string
	// Row of the result's rows the picture is drawn before, past the last for after them all
	At int
}

type Registrant interface {
	Views() []View
}

// What a window docks above its prompt for the session it shows, such as the background processes its commands left running: read again
// every second and a half while the session works or something docked counts by the second, and otherwise only when the session tells
// something
type Dock struct {
	// Reads what the dock shows of the session, off the UI loop, for the profile of the window that shows it, which may be another than its
	// window's. nil shows nothing
	Load func(ctx context.Context, profile, session string) (Docked, error)
}

// What a dock shows of a session at a moment
type Docked interface {
	// Rows at the width, at most limit of what it lists, one line when folded. None when there is nothing to show. Asked on the UI loop on
	// every frame the window is drawn, so it lays out what Load read and reads nothing itself
	Rows(width, limit int, now time.Time, t theme.Theme, folded bool) []string
	// Whether something it shows counts by the second, such as a process still running
	Live(now time.Time) bool
}

// Registrant that docks rows in the windows, reading them through the connection. A registrant that docks says so by having this too
type Docker interface {
	Docks(conn *connect.Client) []Dock
}

type Registry struct {
	registrants []Registrant
	// Views of the registrants by the tool each shows, guarded, and the count of registrations they were made at
	mu     sync.Mutex
	byTool map[string]View
	made   uint64
}

// Registrations into every registry so far: the views a registry keeps by tool are made again once it moved, a registry nested in another
// included
var registered atomic.Uint64

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
	registered.Add(1)
}

func (r *Registry) Views() []View {
	var views []View
	for _, registrant := range r.registrants {
		views = append(views, registrant.Views()...)
	}
	return views
}

// Docks of every registrant that docks, reading through the connection
func (r *Registry) Docks(conn *connect.Client) []Dock {
	var docks []Dock
	for _, registrant := range r.registrants {
		if docker, ok := registrant.(Docker); ok {
			docks = append(docks, docker.Docks(conn)...)
		}
	}
	return docks
}

// Places of what a window shows around its transcript: over its four corners, in rows above it and in rows below it, and beside its bottom
// right in room the window makes for them
const (
	TopLeft     = "top-left"
	TopRight    = "top-right"
	BottomLeft  = "bottom-left"
	BottomRight = "bottom-right"
	DockTop     = "dock-top"
	DockBottom  = "dock-bottom"
	Beside      = "beside"
)

// Columns of transcript a gutter beside it leaves at least, and the columns and rows a band below it leaves
const (
	gutterLeaves   = 72
	bandLeaves     = 24
	bandLeavesRows = 4
)

// Room a stack of boxes cols wide and height high takes beside a transcript of the width and rows: the columns of a gutter at its right,
// the stack at its foot, while the transcript keeps 72 columns. Otherwise the rows of a band under it while it keeps 24 columns and 4 rows;
// none when it fits neither way
func Room(width, rows, cols, height int) (gutter, band int) {
	switch {
	case cols <= 0 || height <= 0:
	case width-cols-2 >= gutterLeaves && rows >= height:
		return cols + 2, 0
	case width-cols-2 >= bandLeaves && rows-height >= bandLeavesRows:
		return 0, height
	}
	return 0, 0
}

// Ambient told the screen cell its boxes beside the transcript start at, their top left, each time the window in view is drawn, and when
// they are not drawn: for an image the terminal places over them by position
type Seated interface {
	Seated(x, y int, shown bool)
}

// Corners of the transcript a window lays boxes over, by the place each is
var corners = []struct {
	place  string
	corner render.Corner
}{{TopLeft, render.TopLeft}, {TopRight, render.TopRight}, {BottomLeft, render.BottomLeft}, {BottomRight, render.BottomRight}}

// What a window shows around its transcript besides the docks of its session, such as the ambient widgets of extensions. Only the window in
// view, the one focused last, shows it
type Ambient interface {
	// Rows of the place at the width: a stack of boxes for a corner, a transcript of the rows given under it. Whole rows for a dock
	Rows(place string, width, rows int, t theme.Theme) []string
	// Count that moves each time what it shows changed, so the rows drawn of it are drawn again only then
	Version() uint64
	// Moves what turns on its own, such as the spinner of a part whose first lines are on their way, by the seconds passed: whether what
	// it shows changed. The window in view steps it with its frames
	Animate(dt float64) bool
	// Whether the frames have to keep coming for it, as while such a spinner turns
	Awake() bool
}

// Registrant that shows things around the windows, reading them through the connection. A registrant that does says so by having this too
type Ambienter interface {
	Ambient(conn *connect.Client) Ambient
}

// What every registrant that has one shows around the windows, those of a registry registered into this one with them
func (r *Registry) Ambients(conn *connect.Client) []Ambient {
	var out []Ambient
	for _, registrant := range r.registrants {
		switch registrant := registrant.(type) {
		case Ambienter:
			out = append(out, registrant.Ambient(conn))
		case *Registry:
			out = append(out, registrant.Ambients(conn)...)
		}
	}
	return out
}

// Sizes a surround keeps the rows of before it lets go of them all, as a window drawn at many sizes in turn would grow it without end
const surroundKept = 32

// What the ambients show around a window: their rows kept and drawn again only once one of them changed, or at a size or look not drawn yet
type Surround struct {
	ambients []Ambient
	// Versions of the ambients the kept rows were drawn at, and those rows by where, at what size and in what look
	seen []uint64
	kept map[surroundAt][]string
	// Where the boxes of each ambient beside the transcript were last laid in the stack of them: the row each starts at and the columns
	// each leaves at its left, the stack being as wide as its widest
	seats [][2]int
}

// Where and how the rows of a surround were drawn
type surroundAt struct {
	place       string
	width, rows int
	look        theme.ID
}

func NewSurround(ambients []Ambient) *Surround {
	return &Surround{ambients: ambients}
}

// Whether nothing shows around the windows
func (s *Surround) Empty() bool { return s == nil || len(s.ambients) == 0 }

// Moves what the ambients turn on their own by the seconds passed: whether any of them changed what it shows
func (s *Surround) Animate(dt float64) bool {
	if s.Empty() {
		return false
	}
	moved := false
	for _, ambient := range s.ambients {
		if ambient.Animate(dt) {
			moved = true
		}
	}
	return moved
}

// Whether the frames have to keep coming for an ambient
func (s *Surround) Awake() bool {
	return !s.Empty() && slices.ContainsFunc(s.ambients, Ambient.Awake)
}

// Rows of the place at the width with the rows given under it, those of every ambient one after the other
func (s *Surround) rows(place string, width, rows int, t theme.Theme) []string {
	if s.stale() || len(s.kept) >= surroundKept {
		clear(s.kept)
	}
	at := surroundAt{place: place, width: width, rows: rows, look: t.ID()}
	if kept, ok := s.kept[at]; ok {
		return kept
	}
	var out []string
	for _, ambient := range s.ambients {
		out = append(out, ambient.Rows(place, width, rows, t)...)
	}
	if s.kept == nil {
		s.kept = map[surroundAt][]string{}
	}
	s.kept[at] = out
	return out
}

// Whether an ambient changed since its rows were drawn, the versions seen now kept
func (s *Surround) stale() bool {
	changed := len(s.seen) != len(s.ambients)
	if changed {
		s.seen = make([]uint64, len(s.ambients))
	}
	for i, ambient := range s.ambients {
		if version := ambient.Version(); version != s.seen[i] {
			s.seen[i], changed = version, true
		}
	}
	return changed
}

// Rows of a dock at the width, those of every ambient one after the other
func (s *Surround) Band(place string, width int, t theme.Theme) []string {
	if s.Empty() {
		return nil
	}
	return s.rows(place, width, 0, t)
}

// Boxes of every ambient beside a transcript of the width and rows, one after the other, each row as wide as the widest, and the room they
// take as Room says. None when they fit neither way
func (s *Surround) Beside(width, rows int, t theme.Theme) (stack []string, gutter, band int) {
	if s.Empty() {
		return nil, 0, 0
	}
	s.seats = s.seats[:0]
	widths := make([]int, len(s.ambients))
	cols := 0
	for i, ambient := range s.ambients {
		s.seats = append(s.seats, [2]int{len(stack), 0})
		for _, row := range ambient.Rows(Beside, width, rows, t) {
			widths[i] = max(widths[i], ansi.StringWidth(row))
			stack = append(stack, row)
		}
		cols = max(cols, widths[i])
	}
	if gutter, band = Room(width, rows, cols, len(stack)); gutter == 0 && band == 0 {
		return nil, 0, 0
	}
	for i := range s.seats {
		s.seats[i][1] = cols - widths[i]
	}
	for i, row := range stack {
		stack[i] = strings.Repeat(" ", cols-ansi.StringWidth(row)) + row
	}
	return stack, gutter, band
}

// Tells every ambient that is Seated where its boxes beside the transcript are drawn on the screen, the stack of them starting at the
// cell x, y, or that they are not drawn
func (s *Surround) Seat(x, y int, shown bool) {
	if s.Empty() {
		return
	}
	for i, ambient := range s.ambients {
		seated, ok := ambient.(Seated)
		if !ok {
			continue
		}
		if !shown || i >= len(s.seats) {
			seated.Seated(0, 0, false)
			continue
		}
		seated.Seated(x+s.seats[i][1], y+s.seats[i][0], true)
	}
}

// Rows of a transcript with the boxes of every corner laid over them, a corner's stack cut to the rows there are. The rows given are
// left as they are
func (s *Surround) Corners(body []string, width int, t theme.Theme) []string {
	if s.Empty() {
		return body
	}
	for _, c := range corners {
		if stack := s.rows(c.place, width, len(body), t); len(stack) > 0 {
			body = render.Lay(body, stack, c.corner, width)
		}
	}
	return body
}

// Keys of every setting the views read
func (r *Registry) Settings() []string {
	var keys []string
	for _, view := range r.Views() {
		for _, key := range view.Settings {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// View of the tool, false when it is shown as its text. Its Result reads the result as the tool returned it, and is never handed a failure
// it does not show, which reads as Failure tells it, nor a result saved to a file for being too long, which reads as Saved tells it, unless
// the tool put something of its own in Display to show in its place, such as a picture or the content an MCP server handed back. Where it
// shows nothing, the text the tool put in Display shows as Displayed lays it out. The views are made once and kept by tool, made again only
// after another registrant came, and what a view makes of a call is kept by what the call holds, so a window that draws a call again, as a
// resize or a reply going on does, draws it from memory. The pictures it shows the window draws as the kit lays them out
func (r *Registry) View(tool string) (View, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := registered.Load(); r.byTool == nil || r.made != now {
		r.byTool, r.made = map[string]View{}, now
		// The first view of a tool shows it, as the registrants come
		for _, view := range r.Views() {
			if _, taken := r.byTool[view.Tool]; !taken {
				r.byTool[view.Tool] = view.guarded()
			}
		}
	}
	view, ok := r.byTool[tool]
	return view, ok
}

// The view with its Line and Result handed the result as the tool returned it, and its Result only the results it shows. A view of a line
// alone keeps showing the text. What each makes of a call is kept
func (v View) guarded() View {
	tool := v.Tool
	if line := v.Line; line != nil {
		v.Line = func(call Call) string {
			key := keyOf(kindLine, tool, call, 0, theme.ID{})
			if said, ok := lined.get(key); ok {
				return said
			}
			call.Result = tools.Unwrapped(call.Result)
			said := line(call)
			lined.put(key, said)
			return said
		}
	}
	result, fails := v.Result, v.Fails
	if result == nil {
		return v
	}
	v.Result = func(call Call, width int, look theme.Theme) *Shown {
		key := keyOf(kindResult, tool, call, width, look.ID())
		if shown, ok := results.get(key); ok {
			return shown
		}
		shown := showing(result, fails, call, width, look)
		results.put(key, shown)
		return shown
	}
	return v
}

// What the view's Result shows of a call, read as the tool returned it: where a result too long for the window went, that it is the same as
// the one before, the failure of a call the view does not show failed, otherwise what the view shows, otherwise what the tool put in
// Display
func showing(result func(call Call, width int, look theme.Theme) *Shown, fails bool, call Call, width int, look theme.Theme) *Shown {
	call.Result = tools.Unwrapped(call.Result)
	if saved := Saved(call, look); saved != nil {
		return saved
	}
	if tools.Repeat(call.Result) {
		return &Shown{Head: render.Dim("The same as its result before", look)}
	}
	if call.Failed && !fails {
		return Failure(call, look)
	}
	if shown := result(call, width, look); shown != nil {
		return shown
	}
	return Displayed(call, look)
}

// Kinds of what is kept of a call
const (
	kindLine = iota
	kindResult
	kindArguments
)

// What something kept of a call was made from: its kind, the tool and the width and look it was made at, whether the call failed and its
// reply ended, a sum of the texts it read with their lengths and a sum of the settings it was handed, so two calls that hold other texts
// never share what was made of them
type basis struct {
	kind          int
	tool          string
	width         int
	look          theme.ID
	failed, ended bool
	text, values  uint64
	sizes         [3]int
}

// Seed of the sums of what is kept
var seed = maphash.MakeSeed()

// What is kept of the call by the view of the tool: the sum of its texts, read once for the very texts of the call before since the window
// asks for its line and its result one after the other, and of every setting the call is handed, each summed on its own and the sums
// added, so their order does not matter and a view that reads one it did not name still sees it change
func keyOf(kind int, tool string, call Call, width int, look theme.ID) basis {
	key := basis{kind: kind, tool: tool, width: width, look: look, failed: call.Failed, ended: call.Ended,
		sizes: [3]int{len(call.Arguments), len(call.Result), len(call.Display)}}
	key.text = summed(call)
	for setting, value := range call.Settings {
		var h maphash.Hash
		h.SetSeed(seed)
		h.WriteString(setting)
		h.WriteByte(0)
		h.WriteString(value)
		key.values += h.Sum64()
	}
	return key
}

// The texts of the call summed last, and their sum. Texts compared with those held cost nothing when they are the very texts
var last struct {
	sync.Mutex
	ok                         bool
	arguments, result, display string
	sum                        uint64
}

// Sum of the texts of a call
func summed(call Call) uint64 {
	last.Lock()
	defer last.Unlock()
	if last.ok && last.arguments == call.Arguments && last.result == call.Result && last.display == call.Display {
		return last.sum
	}
	var h maphash.Hash
	h.SetSeed(seed)
	h.WriteString(call.Arguments)
	h.WriteByte(0)
	h.WriteString(call.Result)
	h.WriteByte(0)
	h.WriteString(call.Display)
	last.ok, last.arguments, last.result, last.display, last.sum = true, call.Arguments, call.Result, call.Display, h.Sum64()
	return last.sum
}

// Most of one kind kept in each of the two generations of memory
const memoryKept = 256

// What was made of calls, kept by what each was made from in two generations: the newer fills, then becomes the older as the older is let
// go of, and a thing asked for again from the older moves to the newer. It holds at most twice memoryKept, however long the app runs
type memory[T any] struct {
	mu           sync.Mutex
	newer, older map[basis]T
}

// Lines of the views, their results and the arguments laid out under the calls, as made last
var (
	lined     memory[string]
	results   memory[*Shown]
	arguments memory[[]string]
)

// What was made from the key, false when nothing kept is
func (m *memory[T]) get(key basis) (T, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if made, ok := m.newer[key]; ok {
		return made, true
	}
	if made, ok := m.older[key]; ok {
		m.keep(key, made)
		return made, true
	}
	var none T
	return none, false
}

// Keeps what was made from the key
func (m *memory[T]) put(key basis, made T) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keep(key, made)
}

// Keeps what was made in the newer generation, which becomes the older once it is full
func (m *memory[T]) keep(key basis, made T) {
	if len(m.newer) >= memoryKept {
		m.older, m.newer = m.newer, nil
	}
	if m.newer == nil {
		m.newer = make(map[basis]T, memoryKept)
	}
	m.newer[key] = made
}

// Views plugins register, read by the windows
type Views struct {
	Registry
}

func New() *Views {
	return &Views{}
}
