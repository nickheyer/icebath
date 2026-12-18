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

// View customizes how a window renders calls to a specific tool.
type View struct {
	// Tool is the tool name or shared view identifier.
	Tool string
	// Line returns summary text shown next to the tool title, or empty to use the default subject.
	Line func(call Call) string
	// Result returns custom formatted output for the call, or nil to use default rendering.
	Result func(call Call, width int, theme theme.Theme) *Shown
	// Fails passes failed calls to Result instead of falling back to Failure.
	Fails bool
	// Latest renders full results only for the latest call to this tool in a reply.
	Latest bool
	// Settings lists config keys passed to the view in Call.Settings.
	Settings []string
	// Tasks returns completed and total task counts for task-list tool calls.
	Tasks func(call Call) (done, total int, ok bool)
}

// Call holds the inputs and outputs of a tool call for rendering.
type Call struct {
	Arguments string
	// Result is the unwrapped tool output (empty while running), including trailing agent notes.
	Result string
	Failed bool
	// Ended reports whether the containing reply has finished.
	Ended bool
	// Display is user-facing output shown instead of Result when non-empty.
	Display string
	// Settings maps subscribed config keys to their YAML-encoded values.
	Settings map[string]string
}

// Shown represents a collapsible formatted tool result.
type Shown struct {
	Head string
	// Folded overrides Head when collapsed; defaults to Head if empty.
	Folded string
	Rows   []string
	// Open starts the block expanded.
	Open bool
	// Keep is the number of preview rows shown when collapsed (0 hides all rows).
	Keep int
	// Kept maps spilled row ranges to full output files loaded when expanded.
	Kept []KeptText
	// Pictures lists inline images positioned at specific row offsets.
	Pictures []*Picture
}

// KeptText maps a contiguous row range [From, To) to a file containing the full output.
type KeptText struct {
	Path     string
	From, To int
}

// Picture holds an inline image and the row index it precedes.
type Picture struct {
	// Data holds thumbnail image bytes; Path points to the full-size local file.
	Data []byte
	Path string
	// Encoded holds base64-encoded image data decoded asynchronously before rendering.
	Encoded string
	// At is the row index before which the image renders (past the end appends it).
	At int
}

type Registrant interface {
	Views() []View
}

// Dock defines a status panel docked above the window prompt and refreshed on session updates or live timers.
type Dock struct {
	// Load fetches dock state asynchronously for the active profile and chronological session chain (nil hides the dock).
	Load func(ctx context.Context, profile string, sessions []string) (Docked, error)
	// Screen is the screen ID opened when clicking the dock header.
	Screen string
}

// Docked represents a snapshot of dock state ready for rendering.
type Docked interface {
	// Rows renders the dock header and items for the given width without performing I/O.
	Rows(width int, now time.Time, t theme.Theme, folded bool) (head, items []string)
	// Live reports whether the dock contains active per-second timers.
	Live(now time.Time) bool
}

// Docker is implemented by registrants that provide window docks.
type Docker interface {
	Docks(conn *connect.Client) []Dock
}

type Registry struct {
	registrants []Registrant
	// byTool caches wrapped views by tool name; mu guards byTool and made.
	mu     sync.Mutex
	byTool map[string]View
	made   uint64
}

// registered tracks total registrations across registries to invalidate cached view maps.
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

// Docks collects all docks from registered Docker providers using conn.
func (r *Registry) Docks(conn *connect.Client) []Dock {
	var docks []Dock
	for _, registrant := range r.registrants {
		if docker, ok := registrant.(Docker); ok {
			docks = append(docks, docker.Docks(conn)...)
		}
	}
	return docks
}

// Placement constants specifying where ambient widgets render around the transcript.
const (
	TopLeft     = "top-left"
	TopRight    = "top-right"
	BottomLeft  = "bottom-left"
	BottomRight = "bottom-right"
	DockTop     = "dock-top"
	DockBottom  = "dock-bottom"
	Beside      = "beside"
)

// Minimum transcript dimensions preserved when placing a gutter or bottom band.
const (
	gutterLeaves   = 72
	bandLeaves     = 24
	bandLeavesRows = 4
)

// FlankPad is the left column padding for widgets placed beside the transcript.
const FlankPad = space.Rail - 1

// Room computes gutter columns or bottom band rows reserved for a cols x height widget stack, returning (0, 0) if neither fits.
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

// Seated is an optional Ambient interface receiving the top-left screen coordinates and visibility of side boxes.
type Seated interface {
	Seated(x, y int, shown bool)
}

// cornerAt pairs a placement constant with its render corner.
type cornerAt struct {
	place  string
	corner render.Corner
}

// corners enumerates the four transcript corners.
var corners = []cornerAt{{TopLeft, render.TopLeft}, {TopRight, render.TopRight}, {BottomLeft, render.BottomLeft}, {BottomRight, render.BottomRight}}

// Pointed is an optional Ambient interface for handling mouse events within relative box coordinates.
type Pointed interface {
	// Pointer handles a mouse event and reports whether the rendered content changed.
	Pointer(place string, x, y int, msg tea.MouseMsg) bool
	// Grabs reports whether a mouse press at (x, y) initiates a drag capture.
	Grabs(place string, x, y int) bool
	// Hover updates pointer hover state ((-1, -1) clears hover) and reports whether rendering changed.
	Hover(place string, x, y int) bool
}

// Ambient defines an overlay or docked widget rendered around the active window's transcript.
type Ambient interface {
	// Rows renders widget rows for the specified placement and dimensions.
	Rows(place string, width, rows int, t theme.Theme) []string
	// Version returns a monotonic counter incremented whenever widget output changes.
	Version() uint64
	// Animate advances time-based animations by dt seconds and reports whether rendering changed.
	Animate(dt float64) bool
	// Awake reports whether the widget requires continued animation frames.
	Awake() bool
}

// Ambienter is implemented by registrants that provide ambient widgets.
type Ambienter interface {
	Ambient(conn *connect.Client) Ambient
}

// Ambients collects Ambient widgets from all registered providers and nested registries.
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

// Surround manages caching, layout, and pointer routing for a window's ambient widgets.
type Surround struct {
	ambients []Ambient
	// seen tracks ambient versions; kept caches rendered rows keyed by placement and size.
	seen []uint64
	kept map[string]surroundRows
	// seats stores (rowOffset, leftPad, rowCount) for each ambient in the side stack.
	seats [][3]int
	// areas tracks rendered widget bounds by region; held and lit track active drag and hover targets.
	areas     map[string][]area
	held, lit *area
}

// surroundRows caches combined widget rows and per-ambient line counts for a placement.
type surroundRows struct {
	at     surroundAt
	rows   []string
	counts []int
}

// area records the bounding rectangle of one ambient widget inside a layout region.
type area struct {
	ambient    int
	place      string
	x, y, w, h int
}

// RegionCorners is the layout region covering corner overlays over the transcript.
const RegionCorners = "corners"

// surroundAt keys cached widget rows by placement, dimensions, theme, and margin inset.
type surroundAt struct {
	place       string
	width, rows int
	look        theme.ID
	inset       int
}

func NewSurround(ambients []Ambient) *Surround {
	return &Surround{ambients: ambients}
}

// Empty reports whether Surround has no ambient widgets.
func (s *Surround) Empty() bool { return s == nil || len(s.ambients) == 0 }

// Animate steps all ambient widgets by dt seconds and reports whether any changed.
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

// Awake reports whether any ambient widget requires animation frames.
func (s *Surround) Awake() bool {
	return !s.Empty() && slices.ContainsFunc(s.ambients, Ambient.Awake)
}

// rows returns cached or freshly rendered rows for place at the given dimensions and theme.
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

// place records bounding rectangles for each ambient's rows within region.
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

// areaAt returns the widget area covering (x, y) in region, or nil.
func (s *Surround) areaAt(region string, x, y int) *area {
	for i := range s.areas[region] {
		a := &s.areas[region][i]
		if x >= a.x && x < a.x+a.w && y >= a.y && y < a.y+a.h {
			return a
		}
	}
	return nil
}

// pointed returns the Pointed widget for a if it implements Pointed.
func (s *Surround) pointed(a *area) (Pointed, bool) {
	if a == nil || a.ambient >= len(s.ambients) {
		return nil, false
	}
	p, ok := s.ambients[a.ambient].(Pointed)
	return p, ok
}

// Covered calls cut with the columns [from, to) each widget of region covers in row y, whether or not it takes the pointer.
func (s *Surround) Covered(region string, y int, cut func(from, to int)) {
	if s.Empty() {
		return
	}
	for _, a := range s.areas[region] {
		if y >= a.y && y < a.y+a.h {
			cut(a.x, a.x+a.w)
		}
	}
}

// On reports whether (x, y) in region hits an interactive ambient widget.
func (s *Surround) On(region string, x, y int) bool {
	if s.Empty() {
		return false
	}
	_, ok := s.pointed(s.areaAt(region, x, y))
	return ok
}

// Pointer routes a mouse event at (x, y) in region (or to an active drag target) and reports whether rendering changed.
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

// Grabs reports whether a mouse press at (x, y) in region initiates a drag capture.
func (s *Surround) Grabs(region string, x, y int) bool {
	if s.Empty() {
		return false
	}
	a := s.areaAt(region, x, y)
	p, ok := s.pointed(a)
	return ok && p.Grabs(a.place, x-a.x, y-a.y)
}

// Hover updates pointer hover state for (x, y) in region (clearing hover when region is empty) and reports changes.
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

// stale checks whether any ambient version changed and updates seen.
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

// Band renders dock rows for place at width and records their hit regions.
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

// Beside renders side-placed boxes and returns the right-aligned stack and reserved gutter/band size, or (nil, 0, 0) if they do not fit.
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

// Seat notifies Seated ambients of their visible screen coordinates beside the transcript.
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

// Corners overlays corner-placed widget stacks onto body with margin padding, recording their hit regions.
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
		// Offset hit boxes past the inner margin facing the transcript.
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

// margined returns a corner stack padded with its inner margin, or nil if it does not fit.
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

// Settings returns the deduplicated list of config keys read by registered views.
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

// View returns the cached, guarded View for tool, or false if the tool uses default rendering.
func (r *Registry) View(tool string) (View, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := registered.Load(); r.byTool == nil || r.made != now {
		r.byTool, r.made = map[string]View{}, now
		// First registered view wins for each tool.
		for _, view := range r.Views() {
			if _, taken := r.byTool[view.Tool]; !taken {
				r.byTool[view.Tool] = view.guarded()
			}
		}
	}
	view, ok := r.byTool[tool]
	return view, ok
}

// guarded wraps Line and Result with result unwrapping, spill/failure handling, and call-keyed caching.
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

// showing resolves the final Shown output for a call, handling spilled files, repeat markers, failures, custom Result, and Display fallback.
func showing(result func(call Call, width int, look theme.Theme) *Shown, fails bool, call Call, width int, look theme.Theme) *Shown {
	call.Result = tools.Unwrapped(call.Result)
	if saved := Saved(call, look); saved != nil {
		return saved
	}
	if tools.Repeat(call.Result) {
		return &Shown{Head: render.Dim("Same as previous result", look)}
	}
	if call.Failed && !fails {
		return Failure(call, look)
	}
	if shown := result(call, width, look); shown != nil {
		return shown
	}
	return Displayed(call, look)
}

// Cache entry kinds for tool call rendering.
const (
	kindLine = iota
	kindResult
	kindArguments
)

// basis is the cache key for rendered call output.
type basis struct {
	kind          int
	tool          string
	width         int
	look          theme.ID
	failed, ended bool
	text, values  uint64
	sizes         [3]int
}

// seed is the hash seed for basis text and settings digests.
var seed = sync.OnceValue(maphash.MakeSeed)

// keyOf constructs a basis cache key for a call, hashing arguments, result, display, and settings.
func keyOf(kind int, tool string, call Call, width int, look theme.ID) basis {
	key := basis{kind: kind, tool: tool, width: width, look: look, failed: call.Failed, ended: call.Ended,
		sizes: [3]int{len(call.Arguments), len(call.Result), len(call.Display)}}
	key.text = summed(call)
	hashSeed := seed()
	for setting, value := range call.Settings {
		var h maphash.Hash
		h.SetSeed(hashSeed)
		h.WriteString(setting)
		h.WriteByte(0)
		h.WriteString(value)
		key.values += h.Sum64()
	}
	return key
}

// last caches the most recent call text hash to avoid re-hashing back-to-back Line/Result lookups.
var last struct {
	sync.Mutex
	ok                         bool
	arguments, result, display string
	sum                        uint64
}

// summed returns a combined hash of call.Arguments, call.Result, and call.Display.
func summed(call Call) uint64 {
	last.Lock()
	defer last.Unlock()
	if last.ok && last.arguments == call.Arguments && last.result == call.Result && last.display == call.Display {
		return last.sum
	}
	var h maphash.Hash
	h.SetSeed(seed())
	h.WriteString(call.Arguments)
	h.WriteByte(0)
	h.WriteString(call.Result)
	h.WriteByte(0)
	h.WriteString(call.Display)
	last.ok, last.arguments, last.result, last.display, last.sum = true, call.Arguments, call.Result, call.Display, h.Sum64()
	return last.sum
}

// memoryKept is the per-generation capacity of the two-generation view cache.
const memoryKept = 256

// memory is a bounded two-generation cache for rendered call output.
type memory[T any] struct {
	mu           sync.Mutex
	newer, older map[basis]T
}

// View caches for call lines, results, and formatted arguments.
var (
	lined     memory[string]
	results   memory[*Shown]
	arguments memory[[]string]
)

// get looks up key in newer then older, promoting hits from older.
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

// put stores made in the cache under key.
func (m *memory[T]) put(key basis, made T) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keep(key, made)
}

// keep inserts key into newer, rotating generations when full.
func (m *memory[T]) keep(key basis, made T) {
	if len(m.newer) >= memoryKept {
		m.older, m.newer = m.newer, nil
	}
	if m.newer == nil {
		m.newer = make(map[basis]T, memoryKept)
	}
	m.newer[key] = made
}

// Views is the global registry of tool call views.
type Views struct {
	Registry
}

func New() *Views {
	return &Views{}
}
