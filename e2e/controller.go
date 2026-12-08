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

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Controller uses the program in a seat the way a user does: it reads the screen to find things by their names, presses the keys the
// screen shows for its buttons, and takes every other key from the program's own key map.
type Controller struct {
	Seat   *Seat
	glyphs theme.Glyphs
	border lipgloss.Border
	keys   *keys.Map
}

// NewController makes a controller for the seat, reading the screen in the glyphs and keys the program starts with.
func NewController(seat *Seat) *Controller {
	bound := keys.Default()
	cards.RegisterHubKeys(bound)
	return &Controller{Seat: seat, glyphs: theme.IcebathGlyphs(), border: theme.IcebathBorder(), keys: bound}
}

// Screen is the program's screen at one moment, as rows of cells.
type Screen struct {
	W, H  int
	Cells [][]uv.Cell
	Alt   bool
	c     *Controller
}

// Box is a rectangle of cells drawn with a border.
type Box struct{ X, Y, W, H int }

// Button is an action the bottom edge of a box offers, with the key the screen shows for it.
type Button struct {
	Label string
	Key   string
	X, Y  int
}

// Row is the selected line of a list, form or menu.
type Row struct {
	X, Y int
	Text string
	Name string
	Mark string
	// Offers lists the labels of the buttons the view showed for the row, without the button that backs out.
	Offers []string
}

// Choice reports whether the row is one value in a set of choices, which the screen marks with a filled or hollow circle, and whether it
// is the value chosen now.
func (c *Controller) Choice(row Row) (choice, chosen bool) {
	return row.Mark == c.glyphs.Live || row.Mark == c.glyphs.Hollow, row.Mark == c.glyphs.Live
}

// View is the box the program gives the keys to: a window or a dialog.
type View struct {
	Box
	Trail   []string
	Buttons []Button
	screen  *Screen
}

// Screen copies the program's current screen.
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

// Settle waits until the program has stopped drawing, or the limit passes.
func (c *Controller) Settle(limit time.Duration) { c.settle(100*time.Millisecond, limit) }

// settle waits until the program has drawn nothing for the quiet time, or the limit passes.
func (c *Controller) settle(quiet, limit time.Duration) {
	wait(limit, func() bool {
		emu := c.Seat.Emulator()
		return emu == nil || !c.Seat.Running() || c.Seat.Quiet(quiet, 200*time.Millisecond) && !emu.Synchronized()
	})
}

// Look returns the screen after the program has stopped drawing.
func (c *Controller) Look() *Screen {
	c.Settle(4 * time.Second)
	return c.Screen()
}

// Until waits for the screen to pass the test, and reports whether it did within the limit.
func (c *Controller) Until(limit time.Duration, test func(*Screen) bool) bool {
	return wait(limit, func() bool { return test(c.Screen()) })
}

// Text returns the cells of row y from column x0 up to x1 as text.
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

// String returns the whole screen as lines of text.
func (s *Screen) String() string {
	lines := make([]string, s.H)
	for y := range lines {
		lines[y] = strings.TrimRight(s.Text(y, 0, s.W), " ")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

// Has reports whether the text shows anywhere on the screen.
func (s *Screen) Has(text string) bool {
	_, _, found := s.Find(text)
	return found
}

// Find returns the cell where the text starts, searching from the top.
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

// Boxes finds every bordered rectangle on the screen by its left and bottom edges, because a notice may cover its top right corner.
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

// Inside reports whether the box lies within the other box.
func (b Box) Inside(other Box) bool {
	return b != other && b.X >= other.X && b.Y >= other.Y && b.X+b.W <= other.X+other.W && b.Y+b.H <= other.Y+other.H
}

// edge splits a box's edge row into its text pieces, which the border line separates, and gives each piece's first column.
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

// title reads the names in the top edge of a box, and whether the box is marked as the one that has the keys.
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

// buttons reads the buttons in the bottom edge of a box. A row of buttons always shows one of them lit, which tells it from a status line.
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

// chord returns the key a button shows in the form the key map reads, or nothing when the word is not a key.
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

// Front returns the window or dialog that has the keys: the marked box with the brightest title, because a dialog dims what is behind it.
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

// ID identifies the view by its title's trail.
func (v *View) ID() string {
	if v == nil {
		return ""
	}
	return strings.Join(v.Trail, " › ")
}

// Text returns the view's text inside its border, with numbers and working marks replaced, so two readings from an unchanged view
// are equal while clocks and counters run.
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

// Working reports whether the view currently draws a spinner inside its border.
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

// Button returns the view's button with the label, ignoring letter case.
func (v *View) Button(label string) (Button, bool) {
	if v != nil {
		for _, button := range v.Buttons {
			if strings.EqualFold(button.Label, label) {
				return button, true
			}
		}
	}
	return Button{}, false
}

// Out returns the button that backs out of the view, which a dialog shows last and a window does not have.
func (v *View) Out() (Button, bool) {
	if v == nil || len(v.Buttons) == 0 {
		return Button{}, false
	}
	last := v.Buttons[len(v.Buttons)-1]
	return last, v.screen.c.Leaves(last.Key)
}

// Selected returns the highlighted line inside the box: the row mark on a background that differs from the box's background. A row
// that spans several lines is returned as a single row.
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

// named returns a row's name: its first column with a letter or a digit in it, after any mark.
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

// columns splits a row where two or more blanks separate its columns.
func columns(text string) []string {
	var parts []string
	for _, part := range strings.Split(text, "  ") {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// Selected returns the view's highlighted row.
func (v *View) Selected() (Row, bool) {
	if v == nil {
		return Row{}, false
	}
	return v.screen.Selected(v.Box)
}

// bound returns the key the program binds to the most of the actions, so one press means "down" or "back" in every list, form and menu.
// Among equals it prefers a key that does not type text.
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

// down, up, pageUp and back are the keys that mean the same thing in every list, form and menu.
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

// Leaves reports whether the key is bound to an action that backs out of a view without doing anything.
func (c *Controller) Leaves(key string) bool {
	for _, action := range []string{"hub.back", "palette.close", "form.cancel", "search.close", "view.leave", "complete.close", "confirm.no",
		"edit.cancel", "capture.cancel", "stash.close", "panel.close"} {
		if slices.Contains(c.keys.Keys(action), key) {
			return true
		}
	}
	return false
}

// Press sends the keys, each in key map spelling, such as ctrl+g.
func (c *Controller) Press(chords ...string) {
	emu := c.Seat.Emulator()
	if emu == nil {
		return
	}
	for _, chord := range chords {
		press := keys.Press(chord)
		c.Seat.Send(emu.Key(term.Key{Code: press.Code, Shifted: press.ShiftedCode, Base: press.BaseCode, Text: press.Text, Mod: uv.KeyMod(press.Mod)}))
	}
}

// Act presses the key the program binds to the action.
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
	emu := c.Seat.Emulator()
	if emu == nil {
		return
	}
	for _, kind := range []term.MouseKind{term.MousePress, term.MouseRelease} {
		if data, ok := emu.Mouse(term.Mouse{X: x, Y: y, Button: uv.MouseLeft, Kind: kind}); ok {
			c.Seat.Send(data)
			time.Sleep(30 * time.Millisecond)
		}
	}
}

// Front returns the view that has the keys after the program has stopped drawing. While the program runs some view always has them, so
// a screen without one is between two views, and Front waits for the next view.
func (c *Controller) Front() *View {
	var view *View
	wait(2*time.Second, func() bool {
		screen := c.Look()
		view = screen.Front()
		return view != nil || !screen.Alt || !c.Seat.Running()
	})
	return view
}

// After returns the view that has the keys once an action has shown on the screen. The program may answer an action a moment after it
// stops drawing, so After waits for the screen to differ from the screen before the action, and then for a longer quiet time.
func (c *Controller) After(before *Screen) *View {
	was := before.Steady()
	wait(time.Second, func() bool { return c.Look().Steady() != was || !c.Seat.Running() })
	c.settle(300*time.Millisecond, 4*time.Second)
	return c.Front()
}

// Steady returns the screen's text with digits and working marks replaced, so a running clock does not count as a change.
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

// Push uses a button: by its key when the screen shows a key for it, and by a click otherwise.
func (c *Controller) Push(button Button) {
	if button.Key != "" {
		c.Press(button.Key)
	} else {
		c.Click(button.X+1, button.Y)
	}
}

// Do uses the front view's button with the label, and reports whether the view has it.
func (c *Controller) Do(label string) bool {
	button, ok := c.Front().Button(label)
	if ok {
		c.Push(button)
	}
	return ok
}

// Back leaves the front view: by its last button when that button backs out, by its close mark when it has no such button and is a
// window, and by the key that backs out of every dialog otherwise.
func (c *Controller) Back() {
	if out, ok := c.Front().Out(); ok {
		c.Push(out)
	} else {
		c.Press(c.back())
	}
}

// Close clicks the close mark in the front view's title, and reports whether the title has a close mark.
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

// selected reads the front view's highlighted row with the buttons the view offers on it, or the command list's highlighted row when
// the command list is open.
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

// step presses a key and waits for the highlight to move off the row. It gives up early when the program draws nothing in answer. It reports
// whether it moved.
func (c *Controller) step(key string, from Row) (Row, bool) {
	c.Press(key)
	var now Row
	moved := func() bool {
		var ok bool
		now, ok = c.selected(c.Screen())
		return ok && (now.Y != from.Y || now.Text != from.Text)
	}
	if wait(500*time.Millisecond, func() bool { return moved() || c.Seat.Ignored(200*time.Millisecond) }) {
		// The row and its buttons arrive in one frame, which may take two reads.
		time.Sleep(10 * time.Millisecond)
	}
	return now, moved()
}

// top moves the highlight to the first row. A highlight that does not move up is there already, which is the usual case.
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

// Rows walks the highlight from the first row to the last and returns every row it passed. It calls page each time the list has scrolled
// a full page past the rows last shown, and stops early when stop accepts a row.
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

// Select moves the highlight to row i from a walk's rows, and reports whether it got there.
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

// Choose highlights the row with the name in the front view and uses the view's first button on it.
func (c *Controller) Choose(name string) bool {
	rows := c.Rows(nil, func(row Row) bool { return row.Name == name })
	if len(rows) == 0 || rows[len(rows)-1].Name != name {
		return false
	}
	view := c.Front()
	if view == nil || len(view.Buttons) == 0 {
		return false
	}
	c.Push(view.Buttons[0])
	return true
}

// Command is one entry in the program's command list.
type Command struct {
	Group  string
	Title  string
	Detail string
	Key    string
}

// commands finds the command list: an unmarked box under the top row that holds the highlight, while the top row shows the search mark.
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

// command reads the command list's highlighted entry. Its group is the heading above it, when a heading shows.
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

// OpenCommands opens the program's command list and reports whether it showed.
func (c *Controller) OpenCommands() bool {
	c.Settle(4 * time.Second)
	c.Act("palette")
	return c.Until(3*time.Second, func(s *Screen) bool { _, ok := s.commands(); return ok })
}

// Commands lists every entry in the program's command list, in list order.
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

// Command runs the command list entry with the title and detail, and reports whether the list had it.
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

// Shot writes the terminal window's picture to path.png and the screen's text to path.txt. It waits for the window to finish drawing.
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

// Describe returns the front view's title, buttons and highlighted row in one line, for a failure message.
func (c *Controller) Describe() string {
	screen := c.Screen()
	view := screen.Front()
	if view == nil {
		return "no view has the keys"
	}
	var labels []string
	for _, button := range view.Buttons {
		labels = append(labels, strings.TrimSpace(button.Label+" "+button.Key))
	}
	row, _ := view.Selected()
	return fmt.Sprintf("view %q, buttons %q, row %q", view.ID(), labels, row.Text)
}
