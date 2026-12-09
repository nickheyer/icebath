package app

import (
	"cmp"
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
	// reread is how often the shown pet's sheet and the profile's hatches are read again, so a pet changed on the server or a hatch started
	// in another terminal shows here too. The pet's settings are not reread, because the kit follows their changes from every terminal.
	reread = 30 * time.Second
	// dozing is the time between two looks at the session while the pet sleeps, and idling the time between two while its box is hidden or
	// it has no sheet. Neither draws anything until the pet changes.
	dozing = 600 * time.Millisecond
	idling = time.Second
	// heart is how long a heart shows beside the pet's title after a fond message.
	heart = 650 * time.Millisecond
)

// settings has the pet's settings that the window follows.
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

// drawing takes the Rendering setting's value, automatic when it is empty, so the pet's pictures and the protocol worked out for them
// always follow the same mode.
func (s *settings) drawing(value string) {
	s.way = cmp.Or(strings.ToLower(text(value)), pictures.Auto)
}

// sleep takes the Sleep delay setting's value in minutes, and keeps the delay before it when the value is not a valid duration.
func (s *settings) sleep(value string) {
	if length, ok := config.Length(held(value), time.Minute); ok {
		s.nap = length
	}
}

// held returns a setting's value decoded from YAML.
func held(value string) any {
	var out any
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// text returns a setting's YAML value as trimmed text. It returns "" for an empty value.
func text(value string) string {
	return strings.TrimSpace(cast.ToString(held(value)))
}

// companion is one terminal's pet beside the focused window: its box, its drawing method and its clock.
type companion struct {
	service  petv1connect.PetServiceClient
	settings configv1connect.ConfigServiceClient
	kit      *tui.Kit
	set      settings
	// name, title and revision describe the pet read last, sheet is its decoded sheet and bounds is the box that every frame fits. The sheet
	// is nil before one is read and while no pet is installed. counts and rows are the sheet's frames per row and its row names, read with
	// it off the UI loop for /pet info.
	name, title, revision string
	sheet                 *pet.Sheet
	bounds                image.Rectangle
	counts                map[string]int
	rows                  []string
	// ways is the number of Look frames on the sheet: zero, the sixteen looking directions, or those and the frame facing front. head is
	// the Look frame the head shows, and -1 while the pet shows its mood's moves.
	ways, head int
	// reading is set while the sheet is read, and polled is when the sheet and the hatches were last read.
	reading bool
	polled  time.Time
	// looks has the looks made so far by what each was made for, and making has those being made off the UI loop.
	looks  map[lookKey]*look
	making map[lookKey]bool
	// proto is the looks' protocol. shown is the look in the box, state its mood, frame its frame, and posed whether
	// shown is a head pose. A shown look made for an older key stays in the box until its replacement is made, so the box never empties or
	// jumps while a look is made. version moves each time the box's rows change: another look or state, the title, the heart, the sleeping
	// mark, and every text-block look's frame. A kitty or positional look's frame moves only its picture, which the kit writes
	// without drawing the window again. reported has the name, method and protocol that report last compared.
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
	// card is the focused session window, and seat is the screen cell where that window last drew the rows beside it, which looking.go
	// works out where the pet looks from. owed is set from a request to draw the window until the window is drawn, so a window that is not
	// drawn, such as one on another workspace or behind a zoomed window, stops the pet's frames.
	card wm.Card
	seat struct {
		x, y int
		ok   bool
	}
	owed bool
	// gen is the clock's generation: an older generation's clock stops at its next beat.
	gen int
	// since is when the window started showing the pet, and hearts is set while the heart shows. fond.said is when the user sent the last
	// message read, and fond.found reports that the message was fond.
	since  time.Time
	hearts bool
	fond   struct {
		said  time.Time
		found bool
	}
	// told is what the server was last told about how the pet is drawn.
	told string
	// boxed and hatchBoxed cache the pet's box and the hatch box as last drawn, with their version and style.
	boxed, hatchBoxed struct {
		ok      bool
		version uint64
		style   theme.ID
		rows    []string
	}
	// hatch is the followed hatch, with its box above the pet's box, and pages has the open Hatch pages showing it.
	hatch watching
	pages map[*hatchPage]bool
	// inset is where the pet's box was last laid among the rows beside the window: its columns in from the widest row, its rows down from
	// the first, under the hatch box and the gap, and whether it was laid at all.
	inset struct {
		x, y  int
		shown bool
	}
}

func newCompanion(conn *connect.Client) *companion {
	return &companion{service: petv1connect.NewPetServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn),
		looks: map[lookKey]*look{}, making: map[lookKey]bool{}, pages: map[*hatchPage]bool{}, state: pet.Idle, head: -1,
		set: settings{scale: pet.DefaultScale, way: pictures.Auto, nap: petconfig.DefaultSleep, look: true}}
}

// start takes the kit as the app starts, acts on the settings and follows the profile's running hatch.
func (c *companion) start(kit *tui.Kit) tea.Cmd {
	c.kit, c.since, c.polled = kit, time.Now(), time.Now()
	return tea.Batch(c.changed(), c.hatches())
}

// changed acts on the pet's settings after one of them changed: it puts the pet away, or reads the chosen pet's sheet, and
// restarts the clock at once, so a pet turned on, resized or drawn another way shows without waiting for the next beat.
func (c *companion) changed() tea.Cmd {
	if c.kit == nil {
		return nil
	}
	c.version++
	// A changed setting changes the drawing report, so the next step sends it again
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

// load reads the chosen pet's sheet off the UI loop, its bytes only when they changed, and decodes it there with the bounds and counts
// that the window needs. The look in the box stays until the new sheet's first look is made.
func (c *companion) load() tea.Cmd {
	if c.reading {
		return nil
	}
	c.reading = true
	name, known := c.set.pick, ""
	if c.name != "" && (name == "" || name == c.name) {
		known = c.revision
	}
	ctx := c.kit.Env.Ctx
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
			// A pet chosen while this one was read is read next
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

// off reports whether the pet is put away or set to draw with no method at all.
func (c *companion) off() bool { return !c.set.on || c.set.way == pictures.Off }

// forget drops the pet read last, because no pet is installed.
func (c *companion) forget() tea.Cmd {
	c.drop()
	c.name, c.title, c.revision, c.sheet, c.counts, c.rows = "", "", "", nil, nil, nil
	return c.touch()
}

// tick is one clock beat: it takes the focused session window, reads the sheet and the hatches again every reread, moves the pet
// on one frame and sets the next beat. A pet that moves beats every pet.Frame. A sleeping pet, a hidden box and a pet without a sheet beat
// slower and draw nothing until they change, and a pet put away beats only to read the hatches.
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
	// The pace is read before the pet moves, because a move asks for the window to be drawn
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

// visible reports whether the pet's box is on the screen: the window laid the box beside its transcript the last time it was drawn, no
// overlay covers the stage, the window is open on the active workspace and neither behind a zoomed window nor a hidden tab, and it was
// drawn since the pet last asked for that.
func (c *companion) visible() bool {
	if !c.inset.shown || c.owed || c.kit.WM.HasOverlay() {
		return false
	}
	holder, ws := c.holder()
	return holder != nil && ws == c.kit.WM.Active() && !c.kit.WM.Covered(c.card)
}

// protocol returns the protocol that the kit picks for the pet's Rendering setting: the requested protocol when the terminal draws it,
// the terminal's best protocol for automatic, and None for text blocks.
func (c *companion) protocol() gfx.Protocol {
	if c.set.way == pictures.Off {
		return gfx.None
	}
	return c.kit.Env.Graphics.Pick(c.set.way).Protocol
}

// step moves the pet on: it works out the state the session puts it in, asks for that state's look and the head pose, and with advance
// set moves the look in the box on one frame. A look still being made leaves the box unchanged, so the box keeps its size and its state
// until the new look is ready, and one look's frame numbers never index another look. Only the clock's beat advances, so one beat moves
// the pet one frame, and only a visible box moves. The window is drawn again only when the box's rows changed, which a kitty
// or positional look never does: such a frame costs only the picture's own bytes.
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
		// The look shown keeps moving until the new state's look is made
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

// advance moves the look in the box on one frame, around to the first after the last. Only a text-block frame changes the box's rows and
// draws the window again. A head pose stays still, a single-frame look has nothing to move, and a hidden box costs nothing.
func (c *companion) advance() {
	if c.posed || c.shown.count() < 2 || !c.visible() {
		return
	}
	c.frame = (c.frame + 1) % c.shown.count()
	if c.shown.show(c.frame) {
		c.version++
	}
}

// display puts the look in the box at the frame, for the state, and closes the look it replaces when no key keeps that look any more.
func (c *companion) display(l *look, state pet.State, frame int, posed bool) {
	if old := c.shown; old != nil && old != l && !c.kept(old) {
		old.close()
	}
	l.show(frame)
	c.shown, c.state, c.frame, c.posed = l, state, frame, posed
	c.version++
}

// kept reports whether the look is among the looks kept for the current key.
func (c *companion) kept(l *look) bool {
	for _, made := range c.looks {
		if made == l {
			return true
		}
	}
	return false
}

// activity returns the session's activity in the window beside the pet. It reports false when the window does not report one.
func (c *companion) activity() (tui.Activity, bool) {
	doing, ok := c.card.(tui.Doing)
	if !ok {
		return tui.Activity{}, false
	}
	return doing.Doing(), true
}

// signals returns the signals that move the pet, read from the session's activity: what the session does, and whether the user's
// last message to it was fond.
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

// key returns the key for the state's look with the current sheet, settings and terminal.
func (c *companion) key(state pet.State) lookKey {
	key := lookKey{revision: c.revision, state: state, proto: c.proto, scale: c.set.scale, width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	return key
}

// lookFor returns the state's look for the current key, and nil while it is made off the UI loop. Looks made for an older key are
// closed, except the one in the box, which stays until show replaces it. A look made for a key that changed while it was made is closed
// as it arrives.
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
	g, sheet, bounds, mode := c.kit.Env.Graphics, c.sheet, c.bounds, c.set.way
	return nil, tui.Behind(func() func() tea.Cmd {
		made := makeLook(g, sheet, bounds, key, mode)
		return func() tea.Cmd {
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

// drop closes every look and empties the box, because the pet was put away or is gone.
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

// holder returns the card that the window manager places for the session window, the window itself or the tabs it is in, and its
// workspace. It returns nil when the window closed.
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

// inside reports whether the first box lies inside the second.
func inside(a, b wm.Box) bool {
	return a.X >= b.X && a.Y >= b.Y && a.X+a.W <= b.X+b.W && a.Y+a.H <= b.Y+b.H
}

// touch draws the session window beside the pet again.
func (c *companion) touch() tea.Cmd {
	if holder, _ := c.holder(); holder != nil {
		c.owed = true
		return c.kit.WM.Touch(holder)
	}
	return nil
}

// report tells the server how this terminal draws the pet, once that changed, for the doctor and the status report.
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

// Seated takes the screen cell where the focused window drew the rows beside its transcript, or that it did not draw them, each time the
// window is drawn.
func (c *companion) Seated(x, y int, shown bool) {
	c.seat.x, c.seat.y, c.seat.ok = x, y, shown
	c.owed = false
	if !shown {
		c.inset.shown = false
	}
}

// Rows returns the rows beside the focused window's transcript: the hatch box while a hatch runs, then space.Gap blank rows, then
// the pet's box. The pet's box gives way whole when the stack does not fit beside the transcript, and the plain style does not show the pet, because
// that style never draws pictures. Where the pet's box lies in the stack is kept for working out where the pet looks.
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

// widest returns the widest row's columns.
func widest(rows []string) int {
	cols := 0
	for _, row := range rows {
		cols = max(cols, ansi.StringWidth(row))
	}
	return cols
}

// fitting returns the stack beside a transcript with the width and rows: the kept boxes, then space.Gap blank rows and the boxes that may
// give way. When the whole stack does not fit, the boxes that may give way are left out whole and the kept boxes stay.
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

// Version returns the count that moves each time the boxes beside the transcript change, pictures that the terminal finished laying out
// included.
func (c *companion) Version() uint64 {
	if c.kit == nil {
		return c.version
	}
	return c.version + c.kit.Env.Graphics.Laid()
}

// Animate and Awake report that the pet moves on its own clock, never on the window's frames.
func (c *companion) Animate(float64) bool { return false }
func (c *companion) Awake() bool          { return false }

// boxPadX is the number of blank columns between a box's side and its content, and boxPadY the number of blank rows between its top or
// bottom and its content.
const (
	boxPadX = space.InsetX
	boxPadY = space.InsetY
)

// edgeRoom returns the columns that a title may take in the top edge of a box inner columns wide inside: the edge less one rule column
// at each end, so a title never meets a corner.
func edgeRoom(inner int) int { return max(inner-2, 0) }

// edgeTitle returns the title for a box's top edge, room columns at most, with a blank at each side so the rule never touches the words.
// The lead and the tail always show when they fit, such as the pet's heart and its sleeping zZ. The name between them shows whole, or as
// its first few words that fit, and is left out when not even its first word fits. Nothing is cut mid-word, and it
// returns "" when nothing fits.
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

// framed returns a titled frame's rows around the lines, inner columns wide inside, with boxPadX blank columns beside the lines and
// boxPadY blank rows above and under them. The title sits in the top edge with a rule column between it and each corner. The callers keep
// every line within the room inside the padding, so the frame always has the same width.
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

// box returns the pet's box: a frame titled with the pet's name, a heart before it a moment after a fond message and zZ after it while the
// pet sleeps, around the look's block of cells with boxPadX blank columns at each side and boxPadY blank rows above and under it. The block
// is always the look's full size, so the box keeps one size whatever the picture shows, and the title never changes its width. It returns
// nil while no look is shown or the look has nothing to draw.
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
