package app

import (
	"image"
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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// How often the sheet of the pet shown is read again, so a pet changed from another window or on the server shows here too
	reread = 30 * time.Second
	// Time between two looks at the session while the pet sleeps, and while it shows nothing
	dozing = 600 * time.Millisecond
	idling = time.Second
	// How long a heart shows beside the pet's title after something fond was said
	heart = 650 * time.Millisecond
)

// Settings of the pet as the window follows them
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
func (s *settings) drawing(value string) { s.way = strings.ToLower(text(value)) }
func (s *settings) size(value string)    { s.scale = pet.Clamp(cast.ToFloat64(held(value))) }
func (s *settings) width(value string)   { s.cols = max(cast.ToInt(held(value)), 0) }

// Length the value names in minutes as the setting keeps it, never when it names none that reads
func (s *settings) sleep(value string) {
	if length, ok := config.Length(held(value), time.Minute); ok {
		s.nap = length
	}
}

// Value a setting holds as YAML
func held(value string) any {
	var out any
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// Text a value holds as YAML, empty for none
func text(value string) string {
	return strings.TrimSpace(cast.ToString(held(value)))
}

// The pet of one terminal, beside the window in view: what it shows, how it is drawn and the clock that moves it
type companion struct {
	service  petv1connect.PetServiceClient
	settings configv1connect.ConfigServiceClient
	kit      *tui.Kit
	set      settings
	// The pet read last: its name, title and the revision of its sheet, the sheet decoded and the box every frame of it fills; no sheet
	// before one is read, or while none is installed
	name, title, revision string
	sheet                 *pet.Sheet
	bounds                image.Rectangle
	// Frames of Look the sheet holds: none, the sixteen ways the pet looks, or them and the frame facing front; and the frame of Look the
	// head shows, -1 while the pet shows the moves of its mood
	ways, head int
	// A reading of the sheet is under way, and when one last ended
	reading bool
	read    time.Time
	// Looks made so far by what they were made for, and those being made off the UI loop
	looks  map[lookKey]*look
	making map[lookKey]bool
	// Way of drawing the looks are made for, and the state shown, its frame, the look it is drawn with and the count that moves each time
	// what the box shows changed
	proto   gfx.Protocol
	state   pet.State
	frame   int
	shown   *look
	version uint64
	// Window it sits beside, the card focused last that says what its session does, and where on the screen its box starts as that window was
	// last drawn, which the way it looks is worked out from (looking.go)
	card wm.Card
	seat struct {
		x, y int
		ok   bool
	}
	// Generation of the clock, which a clock of an older one stops at, and whether one runs
	gen     int
	ticking bool
	// When the window started showing the pet, the ticks it slept so far, whether the heart shows, and the message last read for something
	// fond with what was found
	since  time.Time
	dozed  int
	hearts bool
	fond   struct {
		said  time.Time
		found bool
	}
	// What the server was last told of how the pet is drawn
	told string
	// The box as last drawn, with what it was drawn from
	boxed struct {
		ok      bool
		version uint64
		style   theme.ID
		rows    []string
	}
	// The hatch the window follows, whose box shows above the pet's
	hatch watching
	// Where the box of the pet lies among the rows beside the window as last laid: under the box of a hatch and in from the widest of the
	// rows, and whether it is laid at all
	inset struct {
		x, y  int
		shown bool
	}
}

func newCompanion(conn *connect.Client) *companion {
	return &companion{service: petv1connect.NewPetServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn),
		looks: map[lookKey]*look{}, making: map[lookKey]bool{}, state: pet.Idle, head: -1,
		set: settings{scale: pet.DefaultScale, way: petconfig.DrawAuto, nap: petconfig.DefaultSleep, look: true}}
}

// Takes the kit as the app starts, goes as the settings say and follows the hatch of the profile under way
func (c *companion) start(kit *tui.Kit) tea.Cmd {
	c.kit, c.since = kit, time.Now()
	return tea.Batch(c.changed(), c.hatches())
}

// Goes as the settings say once one of them changed: put away, or read the pet they name, and start the clock; what the terminal draws
// the kit asked as the window opened
func (c *companion) changed() tea.Cmd {
	if c.kit == nil {
		return nil
	}
	c.version++
	var cmds []tea.Cmd
	if c.off() {
		c.drop()
		cmds = append(cmds, c.touch(), c.report())
	} else if c.sheet == nil || c.set.pick != "" && c.set.pick != c.name {
		cmds = append(cmds, c.load())
	}
	if !c.ticking {
		c.ticking = true
		c.gen++
		cmds = append(cmds, c.tick(c.gen))
	}
	return tea.Batch(cmds...)
}

// Reads the sheet of the pet the settings name, its bytes only when they changed, and draws it once it is in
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
		ways := 0
		if err == nil && len(response.GetData()) > 0 {
			if sheet, err = pet.Decode(response.GetData()); err == nil {
				bounds, ways = sheet.Bounds(), len(sheet.Looks())
			}
		}
		return func() tea.Cmd {
			c.reading, c.read = false, time.Now()
			if err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return c.forget()
				}
				return nil
			}
			about := response.GetPet()
			c.name, c.title = about.GetName(), about.GetTitle()
			if sheet == nil {
				c.version++
				return c.touch()
			}
			c.drop()
			c.revision, c.sheet, c.bounds, c.frame, c.ways, c.head = about.GetRevision(), sheet, bounds, 0, ways, -1
			return c.step()
		}
	})
}

// Whether the pet is put away, or drawn by no way at all
func (c *companion) off() bool { return !c.set.on || c.set.way == petconfig.DrawOff }

// Reads again whether the profile shows the pet and which, so a pet put out or away from another terminal or a session shows so here too
func (c *companion) follow() tea.Cmd {
	ctx := c.kit.Env.Ctx
	return tui.Behind(func() func() tea.Cmd {
		shown, err := app.Used(ctx, c.settings, petconfig.Enabled, "")
		if err != nil {
			return nil
		}
		chosen, err := app.Used(ctx, c.settings, petconfig.Chosen, "")
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if app.On(shown) != c.set.on {
				cmds = append(cmds, c.kit.Changed(petconfig.Enabled, shown))
			}
			if text(chosen) != c.set.pick {
				cmds = append(cmds, c.kit.Changed(petconfig.Chosen, chosen))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Lets go of the pet read, none being installed
func (c *companion) forget() tea.Cmd {
	c.drop()
	c.name, c.title, c.revision, c.sheet = "", "", "", nil
	c.version++
	return c.touch()
}

// One beat of the clock: the window in view taken, the sheet and the hatches read again now and then, the pet moved on a frame, and the
// next beat set, sooner while it moves than while it sleeps or shows nothing
func (c *companion) tick(gen int) tea.Cmd {
	if gen != c.gen {
		return nil
	}
	if card := c.kit.Focused(); card != nil {
		if _, ok := card.(tui.Doing); ok {
			c.card = card
		}
	}
	if c.off() {
		return tea.Batch(c.follow(), c.hatches(), tui.After(c.kit.Env.Ctx, reread, func() tea.Cmd { return c.tick(gen) }))
	}
	cmds := []tea.Cmd{c.step()}
	if !c.reading && time.Since(c.read) >= reread {
		cmds = append(cmds, c.load(), c.follow(), c.hatches())
	}
	wait := pet.Frame
	switch {
	case c.sheet == nil || c.card == nil:
		wait = idling
	case c.state == pet.Asleep:
		wait = dozing
	}
	return tea.Batch(append(cmds, tui.After(c.kit.Env.Ctx, wait, func() tea.Cmd { return c.tick(gen) }))...)
}

// Way the pet is drawn now as the kit picks it for the pet's own setting: what the setting asks for when the terminal is found to draw it,
// the best it draws for automatic, none for text blocks
func (c *companion) protocol() gfx.Protocol {
	if c.set.way == petconfig.DrawOff {
		return gfx.None
	}
	return c.kit.Env.Graphics.Pick(c.set.way).Protocol
}

// Moves the pet on: the state the session puts it in, the look of that state made when none is made and the next frame; the window is
// drawn again only when what the box shows changed, the kit placing a frame drawn by position where the box is
func (c *companion) step() tea.Cmd {
	var cmds []tea.Cmd
	if p := c.protocol(); p != c.proto {
		c.drop()
		c.proto = p
	}
	cmds = append(cmds, c.report())
	if c.sheet == nil || !c.set.on {
		return tea.Batch(cmds...)
	}
	now := time.Now()
	before := c.version
	a, doing := c.activity()
	state := pet.Mood(c.signals(now, a, doing), now, c.set.nap)
	head := c.turn(state, a, doing)
	shown, cmd := c.lookFor(state)
	cmds = append(cmds, cmd)
	if head >= 0 {
		turned, made := c.lookFor(pet.Look)
		cmds = append(cmds, made)
		if turned != nil && head < turned.count() {
			shown = turned
		} else {
			head = -1
		}
	}
	switch {
	case shown == nil:
	case head >= 0:
		if state != c.state || shown != c.shown || head != c.frame {
			c.state, c.shown, c.frame = state, shown, head
			c.version++
		}
	case state != c.state || shown != c.shown:
		c.state, c.shown, c.frame = state, shown, 0
		c.version++
	case shown.count() > 1:
		// Every frame draws the window again: its cells show the frame, or the kit finds the box the frame is placed over there
		c.frame = (c.frame + 1) % shown.count()
		c.version++
	}
	if c.state == pet.Asleep {
		if c.dozed++; c.dozed%3 == 0 {
			c.version++
		}
	} else {
		c.dozed = 0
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

// What the session of the window the pet sits beside does, false for a window that does not say
func (c *companion) activity() (tui.Activity, bool) {
	doing, ok := c.card.(tui.Doing)
	if !ok {
		return tui.Activity{}, false
	}
	return doing.Doing(), true
}

// What moves the pet, read from what the session of the window it sits beside does: what it does, and a message the person sent it that was
// fond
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

// What the looks are made for as the settings and the terminal stand now, for the state
func (c *companion) key(state pet.State) lookKey {
	key := lookKey{revision: c.revision, state: state, proto: c.proto, scale: c.set.scale, width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	return key
}

// Look of the state as things stand, nil while it is made off the UI loop: the look of another state shows meanwhile. Looks made for
// what no longer stands are let go of
func (c *companion) lookFor(state pet.State) (*look, tea.Cmd) {
	key := c.key(state)
	for made, l := range c.looks {
		if made.revision != key.revision || made.proto != key.proto || made.cw != key.cw || made.ch != key.ch || made.scale != key.scale ||
			made.width != key.width {
			c.letGo(l)
			delete(c.looks, made)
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
			if key != c.key(key.state) {
				c.letGo(made)
				return nil
			}
			c.looks[key] = made
			return c.step()
		}
	})
}

// Lets go of a look, the terminal letting go of its images
func (c *companion) letGo(l *look) {
	if l == nil {
		return
	}
	if c.shown == l {
		c.shown = nil
	}
	l.close()
}

// Lets go of every look, the terminal letting go of their images, so the pet is drawn anew
func (c *companion) drop() {
	for key, l := range c.looks {
		l.close()
		delete(c.looks, key)
	}
	c.shown = nil
	c.version++
}

// The card the window manager places that holds the window, the window itself or the tabs it is one of, and the space it is on
func (c *companion) holder() (wm.Card, *wm.Workspace) {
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

// Whether the first box lies inside the second
func inside(a, b wm.Box) bool {
	return a.X >= b.X && a.Y >= b.Y && a.X+a.W <= b.X+b.W && a.Y+a.H <= b.Y+b.H
}

// Draws the window the pet sits beside again
func (c *companion) touch() tea.Cmd {
	if c.card == nil {
		return nil
	}
	if holder, _ := c.holder(); holder != nil {
		return c.kit.WM.Touch(holder)
	}
	return nil
}

// Tells the server how the pet is drawn here, once that changed, for the doctor and the report of the installation
func (c *companion) report() tea.Cmd {
	if c.name == "" {
		return nil
	}
	g := c.kit.Env.Graphics
	drawn := c.proto.String()
	switch {
	case !c.set.on || c.set.way == petconfig.DrawOff:
		drawn = petconfig.DrawOff
	case c.proto == gfx.None:
		drawn = petconfig.DrawText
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

// Where the window in view drew the box of the pet on the screen, or that it did not draw it
func (c *companion) Seated(x, y int, shown bool) {
	c.seat.x, c.seat.y, c.seat.ok = x, y, shown
}

// Rows beside the transcript of the window in view: the box of a hatch under way, then the box of the pet, which gives way where both do
// not fit beside the transcript; where the pet's box lies among them is kept for the way it looks
func (c *companion) Rows(place string, width, rows int, t theme.Theme) []string {
	if place != toolsapp.Beside || t.Plain {
		return nil
	}
	above, boxed := c.hatchBox(t), c.box(t)
	stack := fitting(boxed, above, width, rows)
	c.inset.shown = len(boxed) > 0 && len(stack) > len(above)
	c.inset.x, c.inset.y = max(widest(above)-widest(boxed), 0), len(above)
	return stack
}

// Columns of the widest of the rows
func widest(rows []string) int {
	cols := 0
	for _, row := range rows {
		cols = max(cols, ansi.StringWidth(row))
	}
	return cols
}

// The stack of the boxes beside a transcript of the width and rows, the boxes kept whatever when there is room for them alone, those that
// may give way left out where the stack does not fit
func fitting(boxes, kept []string, width, rows int) []string {
	stack := append(append([]string{}, kept...), boxes...)
	if gutter, band := toolsapp.Room(width, rows, widest(stack), len(stack)); gutter == 0 && band == 0 {
		return kept
	}
	return stack
}

// Count that moves each time what the pet shows changed, pictures that came ready included
func (c *companion) Version() uint64 {
	if c.kit == nil {
		return c.version
	}
	return c.version + c.kit.Env.Graphics.Laid()
}

// The pet moves on its own clock, not on the frames of the window
func (c *companion) Animate(float64) bool { return false }
func (c *companion) Awake() bool          { return false }

// Box of the pet: a frame titled with its name, a heart beside it a moment after something fond and the zZ of its sleep, around its frame
// with a blank column at each side; none while it shows nothing
func (c *companion) box(t theme.Theme) []string {
	l := c.shown
	if l == nil || !c.set.on || c.sheet == nil {
		return nil
	}
	if b := &c.boxed; b.ok && b.version == c.Version() && b.style == t.ID() {
		return b.rows
	}
	inner := l.cols + 2
	edge := lipgloss.NewStyle().Foreground(t.Steel)
	title := c.title
	if c.hearts {
		title = lipgloss.NewStyle().Foreground(t.Pulse).Render("♥") + " " + title
	}
	if c.state == pet.Asleep {
		title += lipgloss.NewStyle().Foreground(t.TextDim).Render(" " + []string{"z", "zZ", "zZz"}[c.dozed/3%3])
	}
	head := ansi.Truncate(" "+title+" ", max(inner-2, 0), "...")
	border := t.Border
	rows := []string{edge.Render(border.TopLeft+border.Top) + head + edge.Render(strings.Repeat(border.Top, max(inner-1-ansi.StringWidth(head), 0))+
		border.TopRight)}
	for _, row := range l.at(c.frame, t.Surface) {
		rows = append(rows, edge.Render(border.Left)+" "+row+strings.Repeat(" ", max(l.cols-ansi.StringWidth(row), 0))+" "+edge.Render(border.Right))
	}
	rows = append(rows, edge.Render(border.BottomLeft+strings.Repeat(border.Bottom, inner)+border.BottomRight))
	c.boxed.ok, c.boxed.version, c.boxed.style, c.boxed.rows = true, c.Version(), t.ID(), rows
	return rows
}
