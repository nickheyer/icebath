package app

import (
	"context"
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// View sets how a window shows the calls to one tool, for a tool where a custom line and result are easier to read than the raw arguments
// and text
type View struct {
	// Tool is the tool name for this view, or the shared view name that every tool in a kind sets in its View field, for example the MCP
	// server tools
	Tool string
	// Line returns the text next to the tool title in place of its subject argument. Empty keeps the subject
	Line func(call Call) string
	// Result returns the rows that show the result instead of its text. nil keeps the text
	Result func(call Call, width int, theme theme.Theme) *Shown
	// Fails makes Result show failed calls too, for example command output with the exit status. For any other view, a failed call shows
	// as the sentence from Failure
	Fails bool
	// Latest shows the result only for the newest call to the tool in a reply, and only the line for the other calls. It suits a tool where
	// every result has the full state, for example a task list
	Latest bool
	// Settings lists the setting keys that the view reads. A window passes their values in Call.Settings and updates them when they change
	Settings []string
	// Tasks returns how many tasks in its list a call to a task list tool leaves done, and the total. It returns false when the call does
	// not report tasks
	Tasks func(call Call) (done, total int, ok bool)
}

// Call is a tool call in the form that a window gets
type Call struct {
	Arguments string
	// Result is the result text, empty while the call runs. A view gets the raw tool output, without the block that wraps outside content
	// for the model, but with the notes that the agent added after the output. Decode skips those notes
	Result string
	Failed bool
	// Ended reports whether the reply that contains the call has ended
	Ended bool
	// Display is the text that the tool shows the user instead of the result text, for example the change from a write. It is empty when
	// the result text is all the tool shows
	Display string
	// Settings has the YAML values for the settings that the view reads, by key
	Settings map[string]string
}

// Shown is a result shown as rows under a head that folds them.
type Shown struct {
	Head string
	// Head while the rows are folded, Head when empty
	Folded string
	Rows   []string
	// The rows show until the user folds them
	Open bool
	// Keep is the number of rows that show under the head while it is folded, followed by a row that counts the rest and opens the fold,
	// for output long by nature. Zero shows the head alone while folded
	Keep int
	// Kept lists the files with the full text behind runs of rows, such as a command's whole output when the rows are only the part the
	// model got. The window reads each file once the fold opens and shows every line in place of its run. It is empty when the rows are the
	// whole result
	Kept []KeptText
	// Pictures lists the pictures among the rows. The window draws each picture before its At row with the kit picture element, in the
	// image format that its terminal supports and the Images setting selects. It is empty when the rows are text only
	Pictures []*Picture
}

// KeptText is a file that keeps the full text of the rows from From up to To, ordered by From and apart from the other runs.
type KeptText struct {
	Path     string
	From, To int
}

// Picture is a picture in a result and the row that it precedes
type Picture struct {
	// Data is a small PNG or JPEG copy of the picture, and Path is the full-size file, which only a window on the machine that made the
	// picture can read
	Data []byte
	Path string
	// Encoded is the same picture as base64 text instead of Data, for a picture that arrives as text. The window decodes its bytes off the
	// UI loop while it lays out the picture
	Encoded string
	// At is the index of the result row that the picture precedes. An index past the last row puts the picture after every row
	At int
}

type Registrant interface {
	Views() []View
}

// Dock is a block that a window docks above its prompt for its session, for example the background processes that its commands left
// running. The window reads it again every second and a half while the session works or a docked item counts by the second, and otherwise
// only when the session reports a change
type Dock struct {
	// Load reads the dock content for the window conversation off the UI loop. profile is the profile for the window that shows the
	// conversation, and each window can use another profile. sessions lists every session that the conversation went through, oldest first,
	// with the session that the window shows last, so the leftovers from earlier sessions stay in the dock after a compression continued the
	// conversation in a new session. A nil Load shows nothing
	Load func(ctx context.Context, profile string, sessions []string) (Docked, error)
	// Screen is the screen that a click on the dock's head opens, which lists everything the dock shows. It is empty when the head opens
	// nothing.
	Screen string
}

// Docked is the dock content for a session at one moment
type Docked interface {
	// Rows returns the dock's rows at the width: its head, which always shows, and every row it lists under the head, which the window
	// scrolls beside a scrollbar when they run past the dock's share of rows. A folded dock is only its head. It returns nil when there is
	// nothing to show. The window asks on the UI loop on every frame it draws, so Rows lays out what Load read without reading anything.
	Rows(width int, now time.Time, t theme.Theme, folded bool) (head, items []string)
	// Live reports whether something in the dock counts by the second, for example a process that is still running
	Live(now time.Time) bool
}

// Docker is a registrant that docks rows in the windows and reads them through the connection. A registrant that docks rows implements
// this interface too
type Docker interface {
	Docks(conn *connect.Client) []Dock
}

type Registry struct {
	registrants []Registrant
	// byTool has the guarded registrant views by tool, made has the registration count when byTool was built, and mu guards both
	mu     sync.Mutex
	byTool map[string]View
	made   uint64
}

// registered counts the registrations into every registry so far, including nested registries. A registry builds its views by tool again
// after this count changes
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

// Docks returns the docks from every Docker registrant, which read through the connection
func (r *Registry) Docks(conn *connect.Client) []Dock {
	var docks []Dock
	for _, registrant := range r.registrants {
		if docker, ok := registrant.(Docker); ok {
			docks = append(docks, docker.Docks(conn)...)
		}
	}
	return docks
}

// The place constants set where a window shows things around its transcript: over its four corners, in rows above or below it, and in
// room that the window makes beside its bottom right
const (
	TopLeft     = "top-left"
	TopRight    = "top-right"
	BottomLeft  = "bottom-left"
	BottomRight = "bottom-right"
	DockTop     = "dock-top"
	DockBottom  = "dock-bottom"
	Beside      = "beside"
)

// gutterLeaves is the minimum transcript width in columns beside a gutter, and bandLeaves and bandLeavesRows are the minimum transcript
// columns and rows that remain with a band below the transcript
const (
	gutterLeaves   = 72
	bandLeaves     = 24
	bandLeavesRows = 4
)

// FlankPad is the number of blank columns at the left side of the boxes beside a transcript, the same blank that separates the
// transcript's text and its scrollbar.
const FlankPad = space.Rail - 1

// Room returns the room that a stack of boxes cols wide and height high takes beside a transcript with the width and rows: a gutter's
// columns at the transcript's right while the transcript keeps gutterLeaves columns, with FlankPad blank columns at the stack's left and the
// gutter's own scrollbar rail at its right, so a stack taller than the rows scrolls beside its scrollbar. Otherwise it returns a band's rows
// under the transcript while the transcript keeps bandLeaves columns and bandLeavesRows rows, and zero when the stack fits neither way.
func Room(width, rows, cols, height int) (gutter, band int) {
	side := FlankPad + cols + space.Rail
	switch {
	case cols <= 0 || height <= 0:
	case width-side >= gutterLeaves:
		return side, 0
	case width-cols-2*FlankPad >= bandLeaves && rows-height >= bandLeavesRows:
		return 0, height
	}
	return 0, 0
}

// Seated is an Ambient that learns the screen cell where its boxes beside the transcript start, at their top left, each time the visible
// window is drawn, and learns when the boxes are not drawn. An ambient uses this to place an image that the terminal draws over the boxes
// by position
type Seated interface {
	Seated(x, y int, shown bool)
}

// cornerAt is a transcript corner for boxes, with its place.
type cornerAt struct {
	place  string
	corner render.Corner
}

// corners lists every transcript corner for boxes.
var corners = []cornerAt{{TopLeft, render.TopLeft}, {TopRight, render.TopRight}, {BottomLeft, render.BottomLeft}, {BottomRight, render.BottomRight}}

// Pointed is an Ambient with boxes that take the pointer, such as a box with lines that scroll beside its own scrollbar. Each method gets
// a cell counted from the first cell in the ambient's last drawn rows for the place. A drag that leaves those rows gets cells outside them.
type Pointed interface {
	// Pointer delivers a mouse message at the cell and reports whether what the ambient shows changed
	Pointer(place string, x, y int, msg tea.MouseMsg) bool
	// Grabs reports whether a press at the cell grabs a control, such as a scrollbar thumb, so the drag goes to the ambient
	Grabs(place string, x, y int) bool
	// Hover puts the pointer on the cell, or off every box for -1, -1, and reports whether what the ambient shows changed
	Hover(place string, x, y int) bool
}

// Ambient is something that a window shows around its transcript besides the session docks, for example extension ambient widgets. Only
// the visible window, which is the window that the user focused last, shows ambients
type Ambient interface {
	// Rows returns the rows for the place at the width: a stack of boxes for a corner over a transcript with rows rows, and full-width rows
	// for a dock
	Rows(place string, width, rows int, t theme.Theme) []string
	// Version returns a count that changes each time the ambient content changes, so the window draws the ambient rows again only then
	Version() uint64
	// Animate advances the parts that move on their own by dt seconds, for example the spinner for a part while its first lines are on the
	// way, and reports whether the ambient content changed. The visible window steps it with its frames
	Animate(dt float64) bool
	// Awake reports whether the window must keep drawing frames for the ambient, for example while such a spinner turns
	Awake() bool
}

// Ambienter is a registrant that shows things around the windows and reads them through the connection. A registrant that shows things
// implements this interface too
type Ambienter interface {
	Ambient(conn *connect.Client) Ambient
}

// Ambients returns the Ambient from every Ambienter registrant, including the ambients from each registry registered into this registry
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

// Surround is the set of ambients that a window shows around its transcript. It keeps their rows and draws them again only after an
// ambient changed, or for a size or look that it has not drawn
type Surround struct {
	ambients []Ambient
	// seen has each ambient's version for the kept rows, and kept has the rows by place with their size and look. A place keeps only the
	// rows for its last size, so each ambient's notes from its last drawing, such as the box spots for the pointer, always match the screen
	seen []uint64
	kept map[string]surroundRows
	// seats has each ambient's last spot in the stack of boxes beside the transcript: its first row, its blank columns at the left side in a
	// stack as wide as its widest box, and its rows
	seats [][3]int
	// areas has each ambient's last laid rows around the transcript by region: the corners over the transcript's rows, and each dock's band.
	// held is the area with the ambient that has a drag, and it is nil between drags. lit is the area under the pointer at its last move.
	areas     map[string][]area
	held, lit *area
}

// surroundRows is a place's rows as drawn at a size and in a look, every ambient's rows one after the other, with the number of rows each
// ambient gave.
type surroundRows struct {
	at     surroundAt
	rows   []string
	counts []int
}

// area is where one ambient's rows for a place were laid in a region around the transcript: the ambient, the place, and the rectangle in
// the region's cells.
type area struct {
	ambient    int
	place      string
	x, y, w, h int
}

// RegionCorners is the region over the transcript's rows, where the corner boxes are laid. Each dock's band is a region too, by the dock's
// place.
const RegionCorners = "corners"

// surroundAt keys a surround's drawn rows: their place, size and look, and the margin's columns for a corner stack with its margin.
type surroundAt struct {
	place       string
	width, rows int
	look        theme.ID
	inset       int
}

func NewSurround(ambients []Ambient) *Surround {
	return &Surround{ambients: ambients}
}

// Empty reports whether no ambient shows around the windows
func (s *Surround) Empty() bool { return s == nil || len(s.ambients) == 0 }

// Animate advances every ambient by dt seconds and reports whether any ambient content changed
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

// Awake reports whether any ambient needs more frames
func (s *Surround) Awake() bool {
	return !s.Empty() && slices.ContainsFunc(s.ambients, Ambient.Awake)
}

// rows returns the place's rows at the width with the rows given under it, every ambient's rows one after the other, and each ambient's row
// count.
func (s *Surround) rows(place string, width, rows int, t theme.Theme) surroundRows {
	if s.stale() {
		clear(s.kept)
	}
	at := surroundAt{place: place, width: width, rows: rows, look: t.ID()}
	if kept, ok := s.kept[place]; ok && kept.at == at {
		return kept
	}
	out := surroundRows{at: at}
	for _, ambient := range s.ambients {
		given := ambient.Rows(place, width, rows, t)
		out.rows = append(out.rows, given...)
		out.counts = append(out.counts, len(given))
	}
	if s.kept == nil {
		s.kept = map[string]surroundRows{}
	}
	s.kept[place] = out
	return out
}

// place notes where a place's rows were laid in a region: from the region's cell x, y, w columns wide, each ambient's rows under the one
// before.
func (s *Surround) place(region, place string, drawn surroundRows, x, y, w int) {
	if s.areas == nil {
		s.areas = map[string][]area{}
	}
	for i, n := range drawn.counts {
		if n > 0 {
			s.areas[region] = append(s.areas[region], area{ambient: i, place: place, x: x, y: y, w: w, h: n})
		}
		y += n
	}
}

// areaAt returns the area laid on the region's cell x, y, nil when none is there.
func (s *Surround) areaAt(region string, x, y int) *area {
	for i := range s.areas[region] {
		a := &s.areas[region][i]
		if x >= a.x && x < a.x+a.w && y >= a.y && y < a.y+a.h {
			return a
		}
	}
	return nil
}

// pointed returns the area's ambient when it takes the pointer.
func (s *Surround) pointed(a *area) (Pointed, bool) {
	if a == nil || a.ambient >= len(s.ambients) {
		return nil, false
	}
	p, ok := s.ambients[a.ambient].(Pointed)
	return p, ok
}

// On reports whether the region's cell x, y lies on an ambient's rows that take the pointer, as last laid.
func (s *Surround) On(region string, x, y int) bool {
	if s.Empty() {
		return false
	}
	_, ok := s.pointed(s.areaAt(region, x, y))
	return ok
}

// Pointer delivers a mouse message at the region's cell x, y to the ambient with rows there. A move or a release goes to the ambient that
// has a drag, wherever the pointer is. It reports whether the ambients changed. A press that the ambient grabs keeps the drag with that
// ambient until the button comes up.
func (s *Surround) Pointer(region string, x, y int, msg tea.MouseMsg) bool {
	if s.Empty() {
		return false
	}
	switch msg.(type) {
	case tea.MouseMotionMsg, tea.MouseReleaseMsg:
		a := s.held
		if a == nil {
			return false
		}
		if _, up := msg.(tea.MouseReleaseMsg); up {
			s.held = nil
		}
		p, ok := s.pointed(a)
		return ok && p.Pointer(a.place, x-a.x, y-a.y, msg)
	}
	a := s.areaAt(region, x, y)
	p, ok := s.pointed(a)
	if !ok {
		return false
	}
	if click, pressed := msg.(tea.MouseClickMsg); pressed && click.Button == tea.MouseLeft && p.Grabs(a.place, x-a.x, y-a.y) {
		held := *a
		s.held = &held
	}
	return p.Pointer(a.place, x-a.x, y-a.y, msg)
}

// Grabs reports whether a press at the region's cell x, y grabs a control in an ambient's rows, so the drag goes to that ambient.
func (s *Surround) Grabs(region string, x, y int) bool {
	if s.Empty() {
		return false
	}
	a := s.areaAt(region, x, y)
	p, ok := s.pointed(a)
	return ok && p.Grabs(a.place, x-a.x, y-a.y)
}

// Hover puts the pointer on the region's cell x, y, or off every ambient's rows when the region is "", and reports whether the ambients
// changed. The ambient that the pointer left gets the cell -1, -1.
func (s *Surround) Hover(region string, x, y int) bool {
	if s.Empty() {
		return false
	}
	var now *area
	if region != "" {
		now = s.areaAt(region, x, y)
	}
	changed := false
	if was := s.lit; was != nil && (now == nil || was.ambient != now.ambient || was.place != now.place) {
		if p, ok := s.pointed(was); ok {
			changed = p.Hover(was.place, -1, -1)
		}
		s.lit = nil
	}
	if p, ok := s.pointed(now); ok {
		lit := *now
		s.lit = &lit
		changed = p.Hover(now.place, x-now.x, y-now.y) || changed
	}
	return changed
}

// stale reports whether an ambient changed since its rows were drawn, and records the current versions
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

// Band returns a dock's rows at the width, every ambient's rows one after the other, and notes them as laid from the first cell in the
// dock's region, which is the place itself.
func (s *Surround) Band(place string, width int, t theme.Theme) []string {
	if s.Empty() {
		return nil
	}
	drawn := s.rows(place, width, 0, t)
	if s.areas != nil {
		s.areas[place] = s.areas[place][:0]
	}
	s.place(place, place, drawn, 0, 0, width)
	return drawn.rows
}

// Beside returns every ambient's boxes beside a transcript with the width and rows, each ambient's boxes space.Gap blank rows apart from
// the next ambient's boxes and every row as wide as the widest, and the room they take by Room's measure. When they fit neither way it
// returns a nil stack and zero room, and tells every Seated ambient at once that its boxes are not drawn.
func (s *Surround) Beside(width, rows int, t theme.Theme) (stack []string, gutter, band int) {
	if s.Empty() {
		return nil, 0, 0
	}
	s.seats = s.seats[:0]
	widths := make([]int, len(s.ambients))
	cols := 0
	for i, ambient := range s.ambients {
		boxes := ambient.Rows(Beside, width, rows, t)
		if len(stack) > 0 && len(boxes) > 0 {
			stack = append(stack, make([]string, space.Gap)...)
		}
		s.seats = append(s.seats, [3]int{len(stack), 0, len(boxes)})
		for _, row := range boxes {
			widths[i] = max(widths[i], ansi.StringWidth(row))
			stack = append(stack, row)
		}
		cols = max(cols, widths[i])
	}
	if gutter, band = Room(width, rows, cols, len(stack)); gutter == 0 && band == 0 {
		s.seats = s.seats[:0]
		s.Seat(0, 0, 0, 0)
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

// Seat gives every Seated ambient its boxes' screen spot beside the transcript. The stack starts at the cell x, y, and only the screen
// rows from top up to bottom show it, because a stack that scrolls beside its scrollbar shows only some rows. An ambient with boxes wholly
// outside those rows learns that its boxes are not drawn, and so does every ambient when no row shows.
func (s *Surround) Seat(x, y, top, bottom int) {
	if s.Empty() {
		return
	}
	for i, ambient := range s.ambients {
		seated, ok := ambient.(Seated)
		if !ok {
			continue
		}
		if i >= len(s.seats) || s.seats[i][2] == 0 || y+s.seats[i][0] >= bottom || y+s.seats[i][0]+s.seats[i][2] <= top {
			seated.Seated(0, 0, false)
			continue
		}
		seated.Seated(x+s.seats[i][1], y+s.seats[i][0], true)
	}
}

// Corners returns the transcript rows with every corner's boxes laid over them, and leaves the given rows unchanged. Each corner stack
// takes a margin of blank cells on the sides that face the transcript: inset columns beside it and space.InsetY rows above or under it.
// The margin hides the transcript text there, so no text meets a box edge. A stack that does not fit the rows and the width with its
// margin is left out whole. Corners notes each ambient's box spots in the RegionCorners region, which has the same cells as the transcript's
// rows.
func (s *Surround) Corners(body []string, width, inset int, t theme.Theme) []string {
	if s.Empty() {
		return body
	}
	if s.areas != nil {
		s.areas[RegionCorners] = s.areas[RegionCorners][:0]
	}
	for _, c := range corners {
		stack := s.margined(c, width, len(body), inset, t)
		if len(stack) == 0 {
			continue
		}
		body = render.Lay(body, stack, c.corner, width)
		// The boxes start past the margin on the sides that face the transcript
		cols := ansi.StringWidth(stack[0])
		x, y := 0, 0
		if c.corner == render.TopRight || c.corner == render.BottomRight {
			x = width - cols + inset
		}
		if c.corner == render.BottomLeft || c.corner == render.BottomRight {
			y = len(body) - len(stack) + space.InsetY
		}
		s.place(RegionCorners, c.place, s.rows(c.place, width, len(body), t), x, y, cols-inset)
	}
	return body
}

// margined returns a corner stack with its margin, cached with the stack's rows until they change. It returns nil when the stack and its
// margin do not fit in rows rows and width columns.
func (s *Surround) margined(c cornerAt, width, rows, inset int, t theme.Theme) []string {
	stack := s.rows(c.place, width, rows, t).rows
	if len(stack) == 0 {
		return nil
	}
	at := surroundAt{place: c.place + ":margin", width: width, rows: rows, look: t.ID(), inset: inset}
	if kept, ok := s.kept[at.place]; ok && kept.at == at {
		return kept.rows
	}
	cols := 0
	for _, row := range stack {
		cols = max(cols, ansi.StringWidth(row))
	}
	var out []string
	if len(stack)+space.InsetY <= rows && cols+inset <= width {
		side := strings.Repeat(" ", inset)
		left := c.corner == render.TopLeft || c.corner == render.BottomLeft
		blank := strings.Repeat(" ", cols+inset)
		for _, row := range stack {
			row += strings.Repeat(" ", cols-ansi.StringWidth(row))
			if left {
				out = append(out, row+side)
				continue
			}
			out = append(out, side+row)
		}
		margin := make([]string, space.InsetY)
		for i := range margin {
			margin[i] = blank
		}
		if c.corner == render.TopLeft || c.corner == render.TopRight {
			out = append(out, margin...)
		} else {
			out = append(margin, out...)
		}
	}
	s.kept[at.place] = surroundRows{at: at, rows: out}
	return out
}

// Settings returns the keys for every setting that the views read, without repeats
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

// View returns the view for the tool, or false when the tool shows as its text. Its Result reads the result without the outside content
// block. It never gets a failure that the view does not show, because Failure shows that failure. It also never gets a result that went
// to a file because it was too long, because Saved shows that result, unless the tool set its own Display text instead of the result, for
// example a picture or the content from an MCP server. When Result shows nothing, Displayed lays out the Display text. The views are built
// once and kept by tool, and built again only after another registrant arrives. The view output for a call is cached by the call content,
// so a window that draws a call again, for example on a resize or during an active reply, draws it from memory. The window draws the
// pictures in a view the way the kit lays them out
func (r *Registry) View(tool string) (View, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := registered.Load(); r.byTool == nil || r.made != now {
		r.byTool, r.made = map[string]View{}, now
		// The first view for a tool in registration order wins
		for _, view := range r.Views() {
			if _, taken := r.byTool[view.Tool]; !taken {
				r.byTool[view.Tool] = view.guarded()
			}
		}
	}
	view, ok := r.byTool[tool]
	return view, ok
}

// guarded wraps the view so that Line and Result get the result without the outside content block, and Result gets only the results that
// it shows. A view with only a Line keeps showing the text. guarded caches the Line and Result output for each call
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

// showing returns the rows that the view Result shows for a call, with the result taken out of the outside content block. It shows the
// saved file for a result that was too long for the session, then a note when the result repeats the previous result, then the failure
// for a failed call that the view does not show, then the view output, and finally the Display text from the tool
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

// kindLine, kindResult and kindArguments are the kinds of cached output for a call
const (
	kindLine = iota
	kindResult
	kindArguments
)

// basis is the cache key for output made from a call: its kind, the tool, the width and look for the output, whether the call failed and
// its reply ended, a sum of the call texts with their lengths, and a sum of the settings that the call got. Two calls with different texts
// never share cached output
type basis struct {
	kind          int
	tool          string
	width         int
	look          theme.ID
	failed, ended bool
	text, values  uint64
	sizes         [3]int
}

// seed is the hash seed for the cache key sums
var seed = maphash.MakeSeed()

// keyOf returns the cache key for the call output from the tool view. summed hashes the call texts only once for back-to-back requests
// with the same texts, because the window asks for the line and then the result. keyOf hashes each setting separately and adds the
// hashes, so their order does not matter, and a view that reads a setting it did not list still sees that setting change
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

// last has the call texts that summed hashed last, and their sum. Comparing texts with the stored texts costs nothing when both are the
// identical strings
var last struct {
	sync.Mutex
	ok                         bool
	arguments, result, display string
	sum                        uint64
}

// summed returns the hash for the call texts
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

// memoryKept is the maximum number of entries for one kind in each memory generation
const memoryKept = 256

// memory caches output made from calls by basis in two generations. The newer generation fills and then becomes the older generation,
// which drops the previous older generation, and an entry read again from the older generation moves to the newer generation. It keeps at
// most twice memoryKept entries, however long the app runs
type memory[T any] struct {
	mu           sync.Mutex
	newer, older map[basis]T
}

// lined, results and arguments cache the view lines, the view results and the arguments laid out under the calls
var (
	lined     memory[string]
	results   memory[*Shown]
	arguments memory[[]string]
)

// get returns the cached output for the key, or false when the cache has no entry for the key. An entry found in the older generation
// moves to the newer generation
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

// put caches the output made from the key
func (m *memory[T]) put(key basis, made T) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keep(key, made)
}

// keep stores the output in the newer generation, which becomes the older generation once it is full
func (m *memory[T]) keep(key basis, made T) {
	if len(m.newer) >= memoryKept {
		m.older, m.newer = m.newer, nil
	}
	if m.newer == nil {
		m.newer = make(map[basis]T, memoryKept)
	}
	m.newer[key] = made
}

// Views is the registry for the views that plugins register and the windows read
type Views struct {
	Registry
}

func New() *Views {
	return &Views{}
}
