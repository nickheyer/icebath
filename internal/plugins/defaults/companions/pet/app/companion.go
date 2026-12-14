package app

import (
	"cmp"
	"context"
	"image"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// reread is the polling interval for syncing pet sheets and active hatches across terminals; settings sync via ConfigService.
	reread = 30 * time.Second
	// dozing and idling are the polling intervals while the pet is asleep or hidden.
	dozing = 600 * time.Millisecond
	idling = time.Second
	// heart is how long the heart indicator remains visible after a positive user message.
	heart = 650 * time.Millisecond
)

// settings stores the pet configuration values tracked by the companion window.
type settings struct {
	on    bool
	pick  string
	way   string
	scale float64
	cols  int
	nap   time.Duration
	look  bool
}

func (s *settings) enabled(value string) { s.on = app.On(value) }
func (s *settings) looking(value string) { s.look = app.On(value) }
func (s *settings) chosen(value string)  { s.pick = text(value) }
func (s *settings) size(value string)    { s.scale = pet.Clamp(cast.ToFloat64(held(value))) }
func (s *settings) width(value string)   { s.cols = max(cast.ToInt(held(value)), 0) }

// drawing parses the Rendering setting, defaulting empty values to automatic.
func (s *settings) drawing(value string) {
	s.way = cmp.Or(strings.ToLower(text(value)), pictures.Auto)
}

// sleep parses the Sleep delay setting in minutes, retaining the previous value on invalid input.
func (s *settings) sleep(value string) {
	if length, ok := config.Length(held(value), time.Minute); ok {
		s.nap = length
	}
}

// held decodes a YAML-encoded setting value.
func held(value string) any {
	var out any
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// text decodes a YAML-encoded setting value as trimmed text.
func text(value string) string {
	return strings.TrimSpace(cast.ToString(held(value)))
}

// companion manages the pet widget, rendering protocol, and animation loop for one terminal connection.
type companion struct {
	service  petv1connect.PetServiceClient
	settings configv1connect.ConfigServiceClient
	kit      *tui.Kit
	set      settings
	// Current pet metadata, decoded sprite sheet, bounding box, and layout counts (decoded off the UI loop for /pet info).
	name, title, revision string
	sheet                 *pet.Sheet
	bounds                image.Rectangle
	counts                map[string]int
	rows                  []string
	// Total Look frames on the sheet and the active head pose index (-1 when playing mood animations).
	ways, head int
	// True while a sheet fetch is in progress, and timestamp of the last poll.
	reading bool
	polled  time.Time
	// Cached looks keyed by configuration, and looks currently being built off the UI loop.
	looks  map[lookKey]*look
	making map[lookKey]bool
	// Active rendering state and current look. An existing look remains displayed until its replacement is ready; text-block frames
	// increment version to trigger a redraw, while graphics-protocol frames update pixels directly.
	proto    gfx.Protocol
	state    pet.State
	frame    int
	shown    *look
	posed    bool
	version  uint64
	reported struct {
		name, way string
		proto     gfx.Protocol
	}
	// Focused session card, last rendered anchor cell for head tracking, and pending redraw flag.
	card wm.Card
	seat struct {
		x, y int
		ok   bool
	}
	owed bool
	// Clock generation counter; older timer callbacks exit when incremented.
	gen int
	// Timestamp when the companion appeared, heart indicator state, and last checked user message.
	since  time.Time
	hearts bool
	fond   struct {
		said  time.Time
		found bool
	}
	// Last rendering capability string sent to the server.
	told string
	// Cached rendered boxes for the pet and active hatch.
	boxed, hatchBoxed struct {
		ok      bool
		version uint64
		style   theme.ID
		rows    []string
	}
	// Active hatch tracker and open Hatch page subscribers.
	hatch watching
	pages map[*hatchPage]bool
	// Last layout offset and visibility of the pet box beside the transcript.
	inset struct {
		x, y  int
		shown bool
	}
	// evict removes this companion from the parent connection map when its run ends.
	evict func()
}

func newCompanion(conn *connect.Client, evict func()) *companion {
	return &companion{service: petv1connect.NewPetServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn),
		looks: map[lookKey]*look{}, making: map[lookKey]bool{}, pages: map[*hatchPage]bool{}, state: pet.Idle, head: -1,
		set:   settings{scale: pet.DefaultScale, way: pictures.Auto, nap: petconfig.DefaultSleep, look: true},
		evict: evict}
}

// release frees terminal graphics, active hatch streams, and per-run references on the UI thread.
func (c *companion) release() {
	c.card = nil
	c.told = ""
	c.reading = false
	clear(c.making)
	c.drop()
	if c.hatch.stop != nil {
		c.hatch.stop()
	}
	c.hatch.release()
	c.hatch = watching{}
	clear(c.pages)
	c.boxed.ok, c.hatchBoxed.ok = false, false
	c.reported.name, c.reported.way, c.reported.proto = "", "", gfx.None
	c.inset.shown, c.seat.ok, c.owed, c.hearts = false, false, false, false
	c.fond.said, c.fond.found = time.Time{}, false
	c.gen++
}

// start initializes the companion, resets any previous run state, and begins polling settings and hatches.
func (c *companion) start(kit *tui.Kit) tea.Cmd {
	c.release()
	c.kit, c.since, c.polled = kit, time.Now(), time.Now()
	if kit != nil && kit.Env != nil && kit.Env.Ctx != nil {
		context.AfterFunc(kit.Env.Ctx, func() {
			if c.evict != nil {
				c.evict()
			}
			kit.Apply(func() tea.Cmd {
				if c.kit == kit {
					c.release()
				}
				return nil
			})
		})
	}
	return tea.Batch(c.changed(), c.hatches())
}

// changed applies updated pet settings immediately, hiding the pet or reloading its sheet and resetting the clock.
func (c *companion) changed() tea.Cmd {
	if c.kit == nil {
		return nil
	}
	c.version++
	// Clear reported capabilities so the next step sends an updated report.
	c.reported.name, c.reported.way = "", ""
	var cmds []tea.Cmd
	if c.off() {
		c.drop()
		cmds = append(cmds, c.touch(), c.report())
	} else if c.sheet == nil || c.set.pick != "" && c.set.pick != c.name {
		cmds = append(cmds, c.load())
	}
	c.gen++
	return tea.Batch(append(cmds, c.tick(c.gen))...)
}

// load fetches and decodes the selected pet sheet off the UI loop if the revision changed.
func (c *companion) load() tea.Cmd {
	if c.reading {
		return nil
	}
	c.reading = true
	name, known := c.set.pick, ""
	if c.name != "" && (name == "" || name == c.name) {
		known = c.revision
	}
	kit := c.kit
	ctx := kit.Env.Ctx
	return tui.Behind(func() func() tea.Cmd {
		response, err := c.service.Sheet(ctx, &petv1.SheetRequest{Name: name, Known: known})
		var sheet *pet.Sheet
		var bounds image.Rectangle
		var counts map[string]int
		var rows []string
		ways := 0
		if err == nil && len(response.GetData()) > 0 {
			if sheet, err = pet.Decode(response.GetData()); err == nil {
				bounds, ways, counts, rows = sheet.Bounds(), len(sheet.Looks()), sheet.Counts(), sheet.Layout()
			}
		}
		return func() tea.Cmd {
			if c.kit != kit {
				return nil
			}
			c.reading = false
			if err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return c.forget()
				}
				return nil
			}
			about := response.GetPet()
			renamed := about.GetTitle() != c.title
			c.name, c.title = about.GetName(), about.GetTitle()
			// Reload if the selected pet changed while this fetch was in flight.
			var again tea.Cmd
			if c.set.pick != "" && c.set.pick != c.name && !c.off() {
				again = c.load()
			}
			if sheet == nil {
				if !renamed {
					return again
				}
				c.version++
				return tea.Batch(c.touch(), again)
			}
			c.revision, c.sheet, c.bounds, c.ways, c.head, c.counts, c.rows = about.GetRevision(), sheet, bounds, ways, -1, counts, rows
			c.version++
			return tea.Batch(c.step(false), again)
		}
	})
}

// off reports whether the pet is disabled or rendering is set to Off.
func (c *companion) off() bool { return !c.set.on || c.set.way == pictures.Off }

// forget clears the cached pet when no pet is installed.
func (c *companion) forget() tea.Cmd {
	c.drop()
	c.name, c.title, c.revision, c.sheet, c.counts, c.rows = "", "", "", nil, nil, nil
	return c.touch()
}

// tick advances one animation beat, polling sheets and hatches periodically and pacing beats by visibility and sleep state.
func (c *companion) tick(gen int) tea.Cmd {
	if gen != c.gen {
		return nil
	}
	if card := c.kit.Focused(); card != nil {
		if _, ok := card.(tui.Doing); ok {
			c.card = card
		}
	}
	var cmds []tea.Cmd
	if time.Since(c.polled) >= reread {
		c.polled = time.Now()
		cmds = append(cmds, c.hatches())
		if !c.off() {
			cmds = append(cmds, c.load())
		}
	}
	// Compute wait duration before stepping, since stepping may schedule a redraw.
	wait := reread
	if !c.off() {
		vis := c.visible()
		switch {
		case c.sheet == nil || !vis:
			wait = idling
		case c.state == pet.Asleep:
			wait = dozing
		default:
			wait = pet.Frame
		}
		if vis || c.sheet == nil {
			cmds = append(cmds, c.step(true))
		}
	}
	return tea.Batch(append(cmds, tui.After(c.kit.Env.Ctx, wait, func() tea.Cmd { return c.tick(gen) }))...)
}

// visible reports whether the pet box is currently visible on the active workspace without overlays or occlusion.
func (c *companion) visible() bool {
	if !c.inset.shown || c.owed || c.kit.WM.HasOverlay() {
		return false
	}
	holder, ws := c.holder()
	return holder != nil && ws == c.kit.WM.Active() && !c.kit.WM.Covered(c.card)
}

// protocol returns the graphics protocol selected for the current Rendering setting.
func (c *companion) protocol() gfx.Protocol {
	if c.set.way == pictures.Off {
		return gfx.None
	}
	return c.kit.Env.Graphics.Pick(c.set.way).Protocol
}

// step updates the pet's mood, head pose, and animation frame, building missing looks asynchronously.
func (c *companion) step(advance bool) tea.Cmd {
	c.proto = c.protocol()
	var cmds []tea.Cmd
	if r := &c.reported; r.name != c.name || r.way != c.set.way || r.proto != c.proto {
		r.name, r.way, r.proto = c.name, c.set.way, c.proto
		cmds = append(cmds, c.report())
	}
	if c.sheet == nil || c.off() {
		return tea.Batch(cmds...)
	}
	now := time.Now()
	before := c.version
	a, doing := c.activity()
	state := pet.Mood(c.signals(now, a, doing), now, c.set.nap)
	head := c.head
	if advance || !c.canLook(state) {
		head = c.turn(state, a, doing)
	}
	moved, cmd := c.lookFor(state)
	cmds = append(cmds, cmd)
	if head >= 0 {
		turned, made := c.lookFor(pet.Look)
		cmds = append(cmds, made)
		if turned != nil && head < turned.count() {
			moved = turned
		} else {
			head = -1
		}
	}
	switch {
	case moved == nil:
		// Keep animating the current look until the new state's look finishes building.
		if advance {
			c.advance()
		}
	case head >= 0:
		if moved != c.shown || head != c.frame || state != c.state || !c.posed {
			c.display(moved, state, head, true)
		}
	case moved != c.shown || state != c.state || c.posed:
		c.display(moved, state, 0, false)
	case advance:
		c.advance()
	}
	if hearts := !c.fond.said.IsZero() && c.fond.found && now.Sub(c.fond.said) < heart; hearts != c.hearts {
		c.hearts = hearts
		c.version++
	}
	if c.version != before {
		cmds = append(cmds, c.touch())
	}
	return tea.Batch(cmds...)
}

// advance increments the animation frame and triggers a redraw only when text-block rows changed.
func (c *companion) advance() {
	if c.posed || c.shown.count() < 2 || !c.visible() {
		return
	}
	c.frame = (c.frame + 1) % c.shown.count()
	if c.shown.show(c.frame) {
		c.version++
	}
}

// display switches the active look and closes the replaced one if no longer cached.
func (c *companion) display(l *look, state pet.State, frame int, posed bool) {
	if old := c.shown; old != nil && old != l && !c.kept(old) {
		old.close()
	}
	l.show(frame)
	c.shown, c.state, c.frame, c.posed = l, state, frame, posed
	c.version++
}

// kept reports whether l is still referenced in the looks cache.
func (c *companion) kept(l *look) bool {
	for _, made := range c.looks {
		if made == l {
			return true
		}
	}
	return false
}

// activity returns the focused window's session activity, or false if unavailable.
func (c *companion) activity() (tui.Activity, bool) {
	doing, ok := c.card.(tui.Doing)
	if !ok {
		return tui.Activity{}, false
	}
	return doing.Doing(), true
}

// signals converts session activity and message sentiment into pet.Signals.
func (c *companion) signals(now time.Time, a tui.Activity, doing bool) pet.Signals {
	if !doing {
		return pet.Signals{Last: c.since}
	}
	s := pet.Signals{Busy: a.Busy, Waiting: a.Waiting, Tool: a.Tool, Thinking: a.Thinking, Ended: a.Ended, Failed: a.Failed,
		Finished: a.Finished, Last: a.Last}
	if s.Last.Before(c.since) {
		s.Last = c.since
	}
	if !a.Said.Equal(c.fond.said) {
		c.fond.said, c.fond.found = a.Said, pet.Fond(a.Message)
	}
	if c.fond.found {
		s.Cheered = a.Said
	}
	return s
}

// key builds the cache key for state under the current sheet, settings, and terminal.
func (c *companion) key(state pet.State) lookKey {
	key := lookKey{revision: c.revision, state: state, proto: c.proto, scale: c.set.scale, width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	return key
}

// lookFor returns the cached look for state, or starts building it asynchronously and evicts stale cache entries.
func (c *companion) lookFor(state pet.State) (*look, tea.Cmd) {
	key := c.key(state)
	for made, l := range c.looks {
		if made.stale(key) {
			delete(c.looks, made)
			if l != c.shown {
				l.close()
			}
		}
	}
	if l, ok := c.looks[key]; ok {
		return l, nil
	}
	if c.making[key] {
		return nil, nil
	}
	c.making[key] = true
	kit := c.kit
	g, sheet, bounds, mode := kit.Env.Graphics, c.sheet, c.bounds, c.set.way
	return nil, tui.Behind(func() func() tea.Cmd {
		made := makeLook(g, sheet, bounds, key, mode)
		return func() tea.Cmd {
			if c.kit != kit {
				made.close()
				return nil
			}
			delete(c.making, key)
			if c.sheet != sheet || key != c.key(key.state) || c.off() {
				made.close()
				return nil
			}
			c.looks[key] = made
			return c.step(false)
		}
	})
}

// drop closes all cached looks and clears the displayed box.
func (c *companion) drop() {
	if c.shown != nil && !c.kept(c.shown) {
		c.shown.close()
	}
	for key, l := range c.looks {
		l.close()
		delete(c.looks, key)
	}
	c.shown, c.posed = nil, false
	c.version++
}

// holder returns the window manager card (or enclosing tab container) and workspace for the focused session.
func (c *companion) holder() (wm.Card, *wm.Workspace) {
	if c.card == nil {
		return nil, nil
	}
	m := c.kit.WM
	if ws := m.WorkspaceOf(c.card); ws != nil {
		return c.card, ws
	}
	for _, ws := range m.Workspaces() {
		for _, card := range ws.Cards() {
			if h, ok := card.(wm.Holder); ok && h.Holds(c.card) {
				return card, ws
			}
		}
	}
	return nil, nil
}

// inside reports whether box a fits completely within box b.
func inside(a, b wm.Box) bool {
	return a.X >= b.X && a.Y >= b.Y && a.X+a.W <= b.X+b.W && a.Y+a.H <= b.Y+b.H
}

// touch requests a redraw of the focused session window.
func (c *companion) touch() tea.Cmd {
	if holder, _ := c.holder(); holder != nil {
		c.owed = true
		return c.kit.WM.Touch(holder)
	}
	return nil
}

// report sends terminal rendering capabilities to the server when changed.
func (c *companion) report() tea.Cmd {
	if c.name == "" {
		return nil
	}
	g := c.kit.Env.Graphics
	drawn := c.proto.String()
	switch {
	case !c.set.on || c.set.way == pictures.Off:
		drawn = pictures.WayOff
	case c.proto == gfx.None:
		drawn = pictures.WayBlocks
	}
	var draws []string
	for _, p := range []gfx.Protocol{gfx.KittyCells, gfx.KittyPlaced, gfx.ITerm, gfx.Sixel} {
		if g.Draws(p) {
			draws = append(draws, p.String())
		}
	}
	told := strings.Join(append([]string{c.name, c.set.way, drawn, g.Program()}, draws...), "\x00")
	if told == c.told {
		return nil
	}
	c.told = told
	request := &petv1.DrawnRequest{Name: c.name, Asked: c.set.way, Drawn: drawn, Draws: draws, Terminal: g.Program()}
	ctx := c.kit.Env.Ctx
	return tui.Behind(func() func() tea.Cmd {
		c.service.Drawn(ctx, request)
		return nil
	})
}

// Seated records the anchor cell where the focused window last rendered the companion rows.
func (c *companion) Seated(x, y int, shown bool) {
	c.seat.x, c.seat.y, c.seat.ok = x, y, shown
	c.owed = false
	if !shown {
		c.inset.shown = false
	}
}

// Rows returns the hatch and pet boxes rendered beside the focused transcript, omitting the pet box if it overflows.
func (c *companion) Rows(place string, width, rows int, t theme.Theme) []string {
	if place != toolsapp.Beside {
		return nil
	}
	above := c.hatchBox(t)
	var boxed []string
	if !t.Plain {
		boxed = c.box(t)
	}
	stack := fitting(boxed, above, width, rows)
	c.inset.shown = len(boxed) > 0 && len(stack) > len(above)
	c.inset.x, c.inset.y = max(widest(above)-widest(boxed), 0), len(stack)-len(boxed)
	return stack
}

// widest returns the maximum display width across rows.
func widest(rows []string) int {
	cols := 0
	for _, row := range rows {
		cols = max(cols, ansi.StringWidth(row))
	}
	return cols
}

// fitting appends boxes below kept with a gap, returning only kept if the combined block does not fit.
func fitting(boxes, kept []string, width, rows int) []string {
	stack := slices.Clone(kept)
	if len(stack) > 0 && len(boxes) > 0 {
		stack = append(stack, make([]string, space.Gap)...)
	}
	stack = append(stack, boxes...)
	if gutter, band := toolsapp.Room(width, rows, widest(stack), len(stack)); gutter == 0 && band == 0 {
		return kept
	}
	return stack
}

// Version returns a monotonic version including completed terminal image layouts.
func (c *companion) Version() uint64 {
	if c.kit == nil {
		return c.version
	}
	return c.version + c.kit.Env.Graphics.Laid()
}

// Animate and Awake report that the companion uses its own timer instead of the window's animation loop.
func (c *companion) Animate(float64) bool { return false }
func (c *companion) Awake() bool          { return false }

// Padding columns and rows inside companion boxes.
const (
	boxPadX = space.InsetX
	boxPadY = space.InsetY
)

// edgeRoom returns the available top-border width for a title, excluding one rule column per corner.
func edgeRoom(inner int) int { return max(inner-2, 0) }

// edgeTitle fits the title between lead and tail within room, truncating on word boundaries if needed.
func edgeTitle(room int, lead, name, tail string) string {
	words := strings.Fields(name)
	for n := len(words); n >= 0; n-- {
		title := strings.TrimSpace(lead + strings.Join(words[:n], " ") + tail)
		if n == 0 {
			title = strings.TrimSpace(strings.TrimSpace(lead) + " " + strings.TrimSpace(tail))
		}
		if title == "" {
			return ""
		}
		if head := " " + title + " "; ansi.StringWidth(head) <= room {
			return head
		}
	}
	return ""
}

// framed renders a bordered box around lines with title in the top edge and internal padding.
func framed(title string, lines []string, inner int, t theme.Theme) []string {
	edge := lipgloss.NewStyle().Foreground(t.Steel)
	border := t.Border
	rows := []string{edge.Render(border.TopLeft+border.Top) + title + edge.Render(strings.Repeat(border.Top,
		max(inner-1-ansi.StringWidth(title), 0))+border.TopRight)}
	side, room := strings.Repeat(" ", boxPadX), max(inner-2*boxPadX, 0)
	blank := edge.Render(border.Left) + strings.Repeat(" ", inner) + edge.Render(border.Right)
	for range boxPadY {
		rows = append(rows, blank)
	}
	for _, line := range lines {
		rows = append(rows, edge.Render(border.Left)+side+line+strings.Repeat(" ", max(room-ansi.StringWidth(line), 0))+side+
			edge.Render(border.Right))
	}
	for range boxPadY {
		rows = append(rows, blank)
	}
	return append(rows, edge.Render(border.BottomLeft+strings.Repeat(border.Bottom, inner)+border.BottomRight))
}

// box renders the framed pet widget with mood indicators and cached layout.
func (c *companion) box(t theme.Theme) []string {
	l := c.shown
	if l.count() == 0 || c.off() || c.sheet == nil {
		return nil
	}
	if b := &c.boxed; b.ok && b.version == c.Version() && b.style == t.ID() {
		return b.rows
	}
	inner := l.cols + 2*boxPadX
	heart, doze := "", ""
	if c.hearts {
		heart = lipgloss.NewStyle().Foreground(t.Pulse).Render("♥") + " "
	}
	if c.state == pet.Asleep {
		doze = " " + lipgloss.NewStyle().Foreground(t.TextDim).Render("zZ")
	}
	rows := framed(edgeTitle(edgeRoom(inner), heart, c.title, doze), l.at(t.Surface), inner, t)
	c.boxed.ok, c.boxed.version, c.boxed.style, c.boxed.rows = true, c.Version(), t.ID(), rows
	return rows
}
