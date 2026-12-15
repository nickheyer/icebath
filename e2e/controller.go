//go:build linux

package e2e

import (
	"bytes"
	"fmt"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/term/emu"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Controller drives the program in a Seat by reading the screen, pressing shown button keys, and dispatching bound actions.
type Controller struct {
	Seat   *Seat
	glyphs theme.Glyphs
	border lipgloss.Border
	keys   *keys.Map
}

// NewController creates a Controller configured with the default glyphs, borders, and key bindings.
func NewController(seat *Seat) *Controller {
	bound := keys.Default()
	cards.RegisterHubKeys(bound)
	return &Controller{Seat: seat, glyphs: theme.IcebathGlyphs(), border: theme.IcebathBorder(), keys: bound}
}

// Screen stores a snapshot of the terminal cell grid.
type Screen struct {
	W, H  int
	Cells [][]uv.Cell
	Alt   bool
	c     *Controller
}

// Box is a rectangle of cells drawn with a border.
type Box struct{ X, Y, W, H int }

// Button represents a footer action in a Box along with its shortcut key.
type Button struct {
	Label string
	Key   string
	X, Y  int
}

// Row represents the selected line in a list, form, or menu.
type Row struct {
	X, Y int
	Text string
	Name string
	Mark string
	// Offers lists the labels of non-cancel buttons shown for the row.
	Offers []string
}

// Choice reports whether the row is a radio choice (filled or hollow circle) and whether it is currently selected.
func (c *Controller) Choice(row Row) (choice, chosen bool) {
	return row.Mark == c.glyphs.Live || row.Mark == c.glyphs.Hollow, row.Mark == c.glyphs.Live
}

// View represents the focused window or dialog box.
type View struct {
	Box
	Trail   []string
	Buttons []Button
	screen  *Screen
}

// Screen captures the current terminal screen.
func (c *Controller) Screen() *Screen {
	s := &Screen{c: c}
	emu := c.Seat.Emulator()
	if emu == nil {
		return s
	}
	for {
		before := emu.Generation()
		s.W, s.H = emu.Size()
		s.Alt, s.Cells = emu.AltScreen(), s.Cells[:0]
		for y := range s.H {
			row, _ := emu.Row(emu.Base() + uint64(y))
			for len(row.Cells) < s.W {
				row.Cells = append(row.Cells, uv.EmptyCell)
			}
			s.Cells = append(s.Cells, row.Cells)
		}
		if emu.Generation() == before {
			return s
		}
	}
}

// Settle waits until rendering stabilizes or limit elapses.
func (c *Controller) Settle(limit time.Duration) { c.settle(100*time.Millisecond, limit) }

// settle waits until output has been idle for quiet, or limit elapses.
func (c *Controller) settle(quiet, limit time.Duration) {
	wait(limit, func() bool {
		emu := c.Seat.Emulator()
		return emu == nil || !c.Seat.Running() || c.Seat.Quiet(quiet, 200*time.Millisecond) && !emu.Synchronized()
	})
}

// Look settles rendering and returns the resulting Screen.
func (c *Controller) Look() *Screen {
	c.Settle(4 * time.Second)
	return c.Screen()
}

// Until polls Screen until test returns true or limit elapses.
func (c *Controller) Until(limit time.Duration, test func(*Screen) bool) bool {
	return wait(limit, func() bool { return test(c.Screen()) })
}

// Text returns the text in row y across columns [x0, x1).
func (s *Screen) Text(y, x0, x1 int) string {
	var text strings.Builder
	for x := max(x0, 0); x < min(x1, s.W) && y >= 0 && y < s.H; x++ {
		switch cell := s.Cells[y][x]; {
		case cell.Width == 0:
		case cell.Content == "":
			text.WriteByte(' ')
		default:
			text.WriteString(cell.Content)
		}
	}
	return text.String()
}

// String returns the full screen content as newline-separated lines.
func (s *Screen) String() string {
	lines := make([]string, s.H)
	for y := range lines {
		lines[y] = strings.TrimRight(s.Text(y, 0, s.W), " ")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

// Has reports whether text appears anywhere on the screen.
func (s *Screen) Has(text string) bool {
	_, _, found := s.Find(text)
	return found
}

// Find returns the column and row where text first appears, searching top-down.
func (s *Screen) Find(text string) (int, int, bool) {
	for y := range s.H {
		line := ""
		var columns []int
		for x := range s.W {
			if cell := s.Cells[y][x]; cell.Width > 0 {
				content := cell.Content
				if content == "" {
					content = " "
				}
				for range len(content) {
					columns = append(columns, x)
				}
				line += content
			}
		}
		if at := strings.Index(line, text); at >= 0 {
			return columns[at], y, true
		}
	}
	return 0, 0, false
}

func (s *Screen) at(x, y int) uv.Cell {
	if x < 0 || y < 0 || x >= s.W || y >= s.H {
		return uv.Cell{}
	}
	return s.Cells[y][x]
}

func same(a, b color.Color) bool {
	if a == nil || b == nil {
		return a == b
	}
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	return ar == br && ag == bg && ab == bb
}

func bright(c color.Color) uint32 {
	if c == nil {
		return 0
	}
	r, g, b, _ := c.RGBA()
	return r + g + b
}

// Boxes finds all bordered rectangles using their left and bottom edges, since overlays can cover top-right corners.
func (s *Screen) Boxes() []Box {
	b := s.c.border
	var found []Box
	for y := range s.H {
		for x := range s.W {
			if s.at(x, y).Content != b.TopLeft {
				continue
			}
			bottom := y + 1
			for s.at(x, bottom).Content == b.Left {
				bottom++
			}
			if bottom == y+1 || s.at(x, bottom).Content != b.BottomLeft {
				continue
			}
			for right := x + 3; right < s.W; right++ {
				if s.at(right, bottom).Content == b.BottomRight {
					found = append(found, Box{x, y, right - x + 1, bottom - y + 1})
					break
				}
			}
		}
	}
	return found
}

// Inside reports whether b is strictly contained within other.
func (b Box) Inside(other Box) bool {
	return b != other && b.X >= other.X && b.Y >= other.Y && b.X+b.W <= other.X+other.W && b.Y+b.H <= other.Y+other.H
}

// edge splits a border row into text segments separated by the border rule and returns their starting columns.
func (s *Screen) edge(b Box, y int) (pieces []string, starts []int) {
	rule := s.c.border.Top
	for x := b.X + 1; x < b.X+b.W-1; x++ {
		if s.at(x, y).Content == rule {
			continue
		}
		start := x
		for x < b.X+b.W-1 && s.at(x, y).Content != rule {
			x++
		}
		pieces, starts = append(pieces, s.Text(y, start, x)), append(starts, start)
	}
	return pieces, starts
}

// title parses the breadcrumb trail from a box's top border and reports whether the box is marked focused.
func (s *Screen) title(b Box) (trail []string, marked bool) {
	g := s.c.glyphs
	pieces, starts := s.edge(b, b.Y)
	if len(pieces) == 0 || starts[0] != b.X+2 {
		return nil, false
	}
	name := strings.TrimSpace(pieces[0])
	for _, mark := range []string{g.Notch, g.Grip} {
		if rest, ok := strings.CutPrefix(name, mark); ok {
			name, marked = strings.TrimSpace(rest), true
		}
	}
	if name == g.Close {
		return nil, marked
	}
	name = strings.TrimSpace(strings.TrimPrefix(name, g.Back))
	for _, part := range strings.Split(name, " "+g.Forward+" ") {
		trail = append(trail, strings.TrimSpace(part))
	}
	return trail, marked
}

// buttons parses footer buttons from a box's bottom border, requiring at least one highlighted cell to distinguish it from a status line.
func (s *Screen) buttons(b Box) []Button {
	g := s.c.glyphs
	y := b.Y + b.H - 1
	plain := s.at(b.X, y).Style.Bg
	var found []Button
	lit := false
	for x := b.X + 1; x < b.X+b.W-1; x++ {
		cell := s.at(x, y)
		if !same(cell.Style.Bg, plain) || cell.Style.Attrs&uv.AttrReverse != 0 {
			lit = true
		}
	}
	pieces, starts := s.edge(b, y)
	for i, piece := range pieces {
		for at := 0; at < len(piece); {
			if piece[at] == ' ' {
				at++
				continue
			}
			end := strings.Index(piece[at:], "  ")
			if end < 0 {
				end = len(piece) - at
			}
			words := strings.TrimSpace(piece[at : at+end])
			x := starts[i] + len([]rune(piece[:at]))
			at += end
			if words == g.Back || words == g.Forward {
				continue
			}
			button := Button{Label: words, X: x, Y: y}
			if cut := strings.LastIndex(words, " "); cut > 0 {
				key := s.c.chord(words[cut+1:])
				label := x + len([]rune(words[:cut]))
				if key != "" && !same(s.at(x, y).Style.Fg, s.at(label+1, y).Style.Fg) {
					button.Label, button.Key = words[:cut], key
				}
			}
			found = append(found, button)
		}
	}
	if !lit {
		return nil
	}
	return found
}

// chord normalizes a displayed button shortcut into key-map syntax, or returns "" if invalid.
func (c *Controller) chord(shown string) string {
	for name, symbol := range c.glyphs.Chords {
		if shown == symbol {
			shown = name
		}
	}
	if len([]rune(shown)) > 1 && strings.ToLower(shown) != shown {
		return ""
	}
	parsed, err := keys.Parse(shown)
	if err != nil {
		return ""
	}
	return parsed
}

// Front returns the focused view, preferring the marked box with the brightest title since dialogs dim background views.
func (s *Screen) Front() *View {
	var front *View
	var most uint32
	for _, box := range s.Boxes() {
		trail, marked := s.title(box)
		if !marked {
			continue
		}
		light := bright(s.at(box.X+5, box.Y).Style.Fg)
		if front == nil || light > most || light == most && box.Inside(front.Box) {
			front, most = &View{Box: box, Trail: trail, screen: s}, light
		}
	}
	if front == nil {
		return nil
	}
	holder := front.Box
	for _, box := range s.Boxes() {
		if box.Inside(front.Box) && (holder == front.Box || box.Inside(holder)) && len(s.buttons(box)) > 0 {
			holder = box
		}
	}
	front.Buttons = s.buttons(holder)
	return front
}

// ID joins the view's title breadcrumb into a single identifier.
func (v *View) ID() string {
	if v == nil {
		return ""
	}
	return strings.Join(v.Trail, " › ")
}

// Text returns the view's inner text with digits and spinner glyphs normalized so unchanged views compare equal.
func (v *View) Text() string {
	if v == nil {
		return ""
	}
	var text strings.Builder
	for y := v.Y + 1; y < v.Y+v.H-1; y++ {
		line := strings.TrimRight(v.screen.Text(y, v.X+1, v.X+v.W-1), " ")
		for _, r := range line {
			switch {
			case unicode.IsDigit(r):
				r = '#'
			case slices.Contains(v.screen.c.glyphs.Spinner, string(r)):
				r = '~'
			}
			text.WriteRune(r)
		}
		text.WriteByte('\n')
	}
	return text.String()
}

// Working reports whether a spinner glyph appears inside the view.
func (v *View) Working() bool {
	if v == nil || v.screen == nil || v.screen.c == nil {
		return false
	}
	for y := v.Y + 1; y < v.Y+v.H-1; y++ {
		for x := v.X + 1; x < v.X+v.W-1; x++ {
			if slices.Contains(v.screen.c.glyphs.Spinner, v.screen.at(x, y).Content) {
				return true
			}
		}
	}
	return false
}

// Button finds the view button matching label (case-insensitive).
func (v *View) Button(label string) (Button, bool) {
	return v.ButtonWhere(func(button Button) bool { return strings.EqualFold(button.Label, label) })
}

// ButtonWhere returns the first view button matching match.
func (v *View) ButtonWhere(match func(Button) bool) (Button, bool) {
	if v != nil {
		for _, button := range v.Buttons {
			if match(button) {
				return button, true
			}
		}
	}
	return Button{}, false
}

// Primary returns the view's first non-cancel button, if present.
func (v *View) Primary() (Button, bool) {
	if v == nil || len(v.Buttons) == 0 {
		return Button{}, false
	}
	first := v.Buttons[0]
	if out, leaves := v.Out(); leaves && first == out {
		return Button{}, false
	}
	return first, true
}

// Dialog reports whether the view is a dismissible dialog or sheet.
func (v *View) Dialog() bool {
	_, leaves := v.Out()
	return leaves
}

// Out returns the view's trailing cancel/back button if present.
func (v *View) Out() (Button, bool) {
	if v == nil || len(v.Buttons) == 0 {
		return Button{}, false
	}
	last := v.Buttons[len(v.Buttons)-1]
	return last, v.screen.c.Leaves(last.Key)
}

// Selected returns the highlighted row inside b, merging wrapped continuation lines into one Row.
func (s *Screen) Selected(b Box) (Row, bool) {
	plain := s.at(b.X+1, b.Y+1).Style.Bg
	var row Row
	found := false
	for y := b.Y + 1; y < b.Y+b.H-1; y++ {
		for x := b.X + 1; x < b.X+b.W-1; x++ {
			cell := s.at(x, y)
			if cell.Content != s.c.glyphs.Cursor || same(cell.Style.Bg, plain) {
				continue
			}
			end := x + 1
			for end < b.X+b.W-1 && same(s.at(end, y).Style.Bg, cell.Style.Bg) {
				end++
			}
			text := strings.TrimSpace(s.Text(y, x+1, end))
			if found && row.X == x && s.at(x, y-1).Content == s.c.glyphs.Cursor {
				row.Text += " " + text
			} else {
				row = Row{X: x, Y: y, Text: text}
			}
			found = true
			break
		}
	}
	row.Name = named(row.Text)
	if parts := columns(row.Text); len(parts) > 1 && !worded(parts[0]) {
		row.Mark = parts[0]
	}
	return row, found
}

// named extracts the primary label from a row's first alphanumeric column after any leading marker.
func named(text string) string {
	for _, part := range columns(text) {
		if mark, rest, cut := strings.Cut(part, " "); cut && !worded(mark) {
			part = strings.TrimSpace(rest)
		}
		if worded(part) {
			return part
		}
	}
	return strings.TrimSpace(text)
}

func worded(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// columns splits a row on runs of two or more spaces.
func columns(text string) []string {
	var parts []string
	for _, part := range strings.Split(text, "  ") {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// Selected returns the highlighted row inside the view.
func (v *View) Selected() (Row, bool) {
	if v == nil {
		return Row{}, false
	}
	return v.screen.Selected(v.Box)
}

// bound returns the key bound to the most listed actions, preferring non-character keys on ties.
func (c *Controller) bound(actions ...string) string {
	var order []string
	count := map[string]int{}
	for _, action := range actions {
		for _, chord := range c.keys.Keys(action) {
			if count[chord] == 0 {
				order = append(order, chord)
			}
			count[chord]++
		}
	}
	best := ""
	for _, chord := range order {
		types := len([]rune(chord)) == 1
		if best == "" || count[chord] > count[best] || count[chord] == count[best] && len([]rune(best)) == 1 && !types {
			best = chord
		}
	}
	return best
}

// down, up, pageUp, and back resolve shared navigation keys across lists, forms, and menus.
func (c *Controller) down() string {
	return c.bound("list.down", "search.next", "form.next", "palette.down", "complete.next")
}

func (c *Controller) up() string {
	return c.bound("list.up", "search.prev", "form.prev", "palette.up", "complete.prev")
}

func (c *Controller) pageUp() string { return c.bound("list.page.up", "palette.page.up") }

func (c *Controller) back() string {
	return c.bound("hub.back", "palette.close", "form.cancel", "search.close", "view.leave", "complete.close")
}

// Leaves reports whether key is bound to a non-destructive cancel or back action.
func (c *Controller) Leaves(key string) bool {
	for _, action := range []string{"hub.back", "palette.close", "form.cancel", "search.close", "view.leave", "complete.close", "confirm.no",
		"edit.cancel", "capture.cancel", "stash.close", "panel.close"} {
		if slices.Contains(c.keys.Keys(action), key) {
			return true
		}
	}
	return false
}

// Press sends key chords in key-map syntax (for example, "ctrl+g").
func (c *Controller) Press(chords ...string) {
	em := c.Seat.Emulator()
	if em == nil {
		return
	}
	for _, chord := range chords {
		press := keys.Press(chord)
		c.Seat.Send(em.Key(emu.Key{Code: press.Code, Shifted: press.ShiftedCode, Base: press.BaseCode, Text: press.Text, Mod: uv.KeyMod(press.Mod)}))
	}
}

// Act dispatches the primary key bound to action.
func (c *Controller) Act(action string) {
	c.Press(c.keys.First(action))
}

// Type sends the text as typed characters.
func (c *Controller) Type(text string) {
	for _, r := range text {
		c.Seat.Send([]byte(string(r)))
		time.Sleep(2 * time.Millisecond)
	}
}

// Click presses and releases the left mouse button on a cell.
func (c *Controller) Click(x, y int) {
	em := c.Seat.Emulator()
	if em == nil {
		return
	}
	for _, kind := range []emu.MouseKind{emu.MousePress, emu.MouseRelease} {
		if data, ok := em.Mouse(emu.Mouse{X: x, Y: y, Button: uv.MouseLeft, Kind: kind}); ok {
			c.Seat.Send(data)
			time.Sleep(30 * time.Millisecond)
		}
	}
}

// Front waits for rendering to settle and returns the focused view, retrying across brief view transitions.
func (c *Controller) Front() *View {
	var view *View
	wait(2*time.Second, func() bool {
		screen := c.Look()
		view = screen.Front()
		return view != nil || !screen.Alt || !c.Seat.Running()
	})
	return view
}

// After waits for the screen to change from before, settles, and returns the focused view.
func (c *Controller) After(before *Screen) *View {
	was := before.Steady()
	wait(time.Second, func() bool { return c.Look().Steady() != was || !c.Seat.Running() })
	c.settle(300*time.Millisecond, 4*time.Second)
	return c.Front()
}

// Steady returns the screen text with digits and spinners normalized so timers do not register as changes.
func (s *Screen) Steady() string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsDigit(r):
			return '#'
		case slices.Contains(s.c.glyphs.Spinner, string(r)):
			return '~'
		}
		return r
	}, s.String())
}

// Push activates button via its shortcut key if shown, or by clicking it.
func (c *Controller) Push(button Button) {
	if button.Key != "" {
		c.Press(button.Key)
	} else {
		c.Click(button.X+1, button.Y)
	}
}

// Do activates the front view's button matching label and reports whether it was found.
func (c *Controller) Do(label string) bool {
	button, ok := c.Front().Button(label)
	if ok {
		c.Push(button)
	}
	return ok
}

// Back exits the front view via its cancel button if present, or via the back key.
func (c *Controller) Back() {
	if out, ok := c.Front().Out(); ok {
		c.Push(out)
	} else {
		c.Press(c.back())
	}
}

// Close clicks the title-bar close glyph on the front view if present.
func (c *Controller) Close() bool {
	view := c.Front()
	if view == nil {
		return false
	}
	for x := view.X + view.W - 2; x > view.X+2; x-- {
		if view.screen.at(x, view.Y).Content == c.glyphs.Close {
			c.Click(x, view.Y)
			return true
		}
	}
	return false
}

// selected returns the highlighted row in the open command palette or the front view, along with its non-cancel buttons.
func (c *Controller) selected(s *Screen) (Row, bool) {
	if box, ok := s.commands(); ok {
		return s.Selected(box)
	}
	view := s.Front()
	row, ok := view.Selected()
	if ok {
		out, leaves := view.Out()
		for _, button := range view.Buttons {
			if !leaves || button != out {
				row.Offers = append(row.Offers, button.Label)
			}
		}
	}
	return row, ok
}

// step presses key and waits for the selection to move off from, returning early if the program ignores the input.
func (c *Controller) step(key string, from Row) (Row, bool) {
	c.Press(key)
	var now Row
	moved := func() bool {
		var ok bool
		now, ok = c.selected(c.Screen())
		return ok && (now.Y != from.Y || now.Text != from.Text)
	}
	if wait(500*time.Millisecond, func() bool { return moved() || c.Seat.Ignored(200*time.Millisecond) }) {
		// The row and its buttons can span two emulator reads.
		time.Sleep(10 * time.Millisecond)
	}
	return now, moved()
}

// top moves the selection to the first row.
func (c *Controller) top() (Row, bool) {
	row, ok := c.selected(c.Look())
	next, moved := c.step(c.up(), row)
	if !moved {
		return row, ok
	}
	row = next
	for _, key := range []string{c.pageUp(), c.up()} {
		for range 4000 {
			next, moved := c.step(key, row)
			if !moved {
				break
			}
			row = next
		}
	}
	return row, ok
}

// Rows traverses from the first row to the last, calling page after each full scroll and stopping early if stop returns true.
func (c *Controller) Rows(page func(), stop func(Row) bool) []Row {
	row, ok := c.top()
	if !ok {
		return nil
	}
	rows := []Row{row}
	low, high, scrolled := row.Y, row.Y, 0
	for len(rows) < 4000 && (stop == nil || !stop(row)) {
		next, moved := c.step(c.down(), row)
		if !moved || len(rows) > 1 && next.Y == rows[0].Y && next.Text == rows[0].Text {
			break
		}
		if next.Y <= row.Y {
			scrolled++
		}
		low, high = min(low, next.Y), max(high, next.Y)
		if scrolled > high-low && page != nil {
			scrolled = 0
			page()
		}
		row = next
		rows = append(rows, row)
	}
	if scrolled > 0 && page != nil {
		page()
	}
	return rows
}

// Select navigates the selection to rows[i] and reports whether it reached it.
func (c *Controller) Select(rows []Row, i int) bool {
	seek := func(row Row) int {
		nth := 0
		for at, each := range rows {
			if each.Name == row.Name && each.Y == row.Y {
				return at
			}
			if each.Name == row.Name {
				nth = at
			}
		}
		if rows[nth].Name == row.Name {
			return nth
		}
		return -1
	}
	row, ok := c.selected(c.Look())
	if !ok {
		return false
	}
	at := seek(row)
	if at < 0 || rows[at].Name != rows[i].Name && countNamed(rows, row.Name) > 1 {
		row, _ = c.top()
		at = 0
	}
	for ; at != i; at += sign(i - at) {
		key := c.down()
		if i < at {
			key = c.up()
		}
		next, moved := c.step(key, row)
		if !moved {
			break
		}
		row = next
	}
	if row.Name == rows[i].Name {
		return true
	}
	row, _ = c.top()
	for range i {
		next, moved := c.step(c.down(), row)
		if !moved {
			break
		}
		row = next
	}
	return row.Name == rows[i].Name
}

func countNamed(rows []Row, name string) int {
	n := 0
	for _, row := range rows {
		if row.Name == name {
			n++
		}
	}
	return n
}

func sign(n int) int {
	if n < 0 {
		return -1
	}
	return 1
}

// Choose selects the row matching name (case-insensitive) in the front view and activates its primary button.
func (c *Controller) Choose(name string) bool {
	return c.ChooseWhere(func(row Row) bool { return strings.EqualFold(row.Name, name) })
}

// ChooseWhere selects the first row matching match in the front view and activates its primary button.
func (c *Controller) ChooseWhere(match func(Row) bool) bool {
	rows := c.Rows(nil, match)
	if len(rows) == 0 || !match(rows[len(rows)-1]) {
		return false
	}
	button, ok := c.Front().Primary()
	if !ok {
		return false
	}
	c.Push(button)
	return true
}

// WaitReady waits until the front view is present, has no active spinner, and rendering settles.
func (c *Controller) WaitReady(limit time.Duration) *View {
	c.Until(limit, func(s *Screen) bool {
		if !c.Seat.Running() {
			return true
		}
		view := s.Front()
		return view != nil && !view.Working()
	})
	return c.Front()
}

// Command represents an entry in the command palette.
type Command struct {
	Group  string
	Title  string
	Detail string
	Key    string
}

// commands locates the open command palette box below the search bar.
func (s *Screen) commands() (Box, bool) {
	if !strings.Contains(s.Text(0, 0, s.W), s.c.glyphs.Search) {
		return Box{}, false
	}
	for _, box := range s.Boxes() {
		if trail, _ := s.title(box); trail != nil || box.Y > 2 {
			continue
		}
		if _, ok := s.Selected(box); ok {
			return box, true
		}
	}
	return Box{}, false
}

// command parses the highlighted command palette entry and its enclosing section heading.
func (s *Screen) command(box Box) (Command, bool) {
	row, ok := s.Selected(box)
	if !ok {
		return Command{}, false
	}
	parts := columns(row.Text)
	if len(parts) == 0 {
		return Command{}, false
	}
	entry := Command{Title: parts[0]}
	if last := parts[len(parts)-1]; len(parts) > 1 && !slices.ContainsFunc(strings.Fields(last), func(word string) bool { return s.c.chord(word) == "" }) {
		entry.Key, parts = last, parts[:len(parts)-1]
	}
	entry.Detail = strings.Join(parts[1:], " ")
	for y := row.Y - 1; y > box.Y; y-- {
		parts := columns(s.Text(y, box.X+1, box.X+box.W-1))
		if len(parts) > 0 && parts[0] == strings.ToUpper(parts[0]) && parts[0] != strings.ToLower(parts[0]) && !slices.ContainsFunc(parts[1:], worded) {
			entry.Group = parts[0]
			break
		}
	}
	return entry, true
}

// OpenCommands opens the command palette and waits for it to appear.
func (c *Controller) OpenCommands() bool {
	c.Settle(4 * time.Second)
	c.Act("palette")
	return c.Until(3*time.Second, func(s *Screen) bool { _, ok := s.commands(); return ok })
}

// Commands returns all entries in the command palette in order.
func (c *Controller) Commands() []Command {
	if !c.OpenCommands() {
		return nil
	}
	defer c.Act("palette.close")
	var found []Command
	group := ""
	c.Rows(nil, func(Row) bool {
		s := c.Screen()
		box, ok := s.commands()
		if !ok {
			return true
		}
		if entry, ok := s.command(box); ok {
			if entry.Group == "" {
				entry.Group = group
			}
			group = entry.Group
			found = append(found, entry)
		}
		return false
	})
	return found
}

// Command filters the command palette for title and detail, picks the matching entry, and reports whether it succeeded.
func (c *Controller) Command(title, detail string) bool {
	if !c.OpenCommands() {
		return false
	}
	c.Type(title)
	c.Settle(2 * time.Second)
	found := false
	c.Rows(nil, func(Row) bool {
		s := c.Screen()
		if box, ok := s.commands(); ok {
			entry, _ := s.command(box)
			found = entry.Title == title && (detail == "" || entry.Detail == detail || strings.HasPrefix(detail, strings.TrimSuffix(entry.Detail, c.glyphs.Ellipsis)))
		}
		return found
	})
	if !found {
		c.Act("palette.close")
		return false
	}
	c.Act("palette.pick")
	return true
}

// Shot saves a PNG screenshot to path.png and the screen text to path.txt after rendering settles.
func (c *Controller) Shot(path string) error {
	screen := c.Look()
	picture := c.Seat.Grab()
	wait(2*time.Second, func() bool {
		time.Sleep(50 * time.Millisecond)
		again := c.Seat.Grab()
		equal := bytes.Equal(picture.Pix, again.Pix)
		picture = again
		return equal
	})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var data bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&data, picture); err != nil {
		return err
	}
	if err := os.WriteFile(path+".png", data.Bytes(), 0o644); err != nil {
		return err
	}
	return os.WriteFile(path+".txt", []byte(screen.String()), 0o644)
}

// Describe formats the front view's ID, buttons, and selected row for error messages.
func (c *Controller) Describe() string {
	screen := c.Screen()
	view := screen.Front()
	if view == nil {
		return "no focused view"
	}
	var labels []string
	for _, button := range view.Buttons {
		labels = append(labels, strings.TrimSpace(button.Label+" "+button.Key))
	}
	row, _ := view.Selected()
	return fmt.Sprintf("view %q, buttons %q, row %q", view.ID(), labels, row.Text)
}
