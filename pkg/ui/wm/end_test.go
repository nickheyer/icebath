package wm

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
)

type recordingCard struct {
	key    string
	sticky bool
	msgs   []tea.Msg
	cmd    tea.Cmd
}

func (c *recordingCard) Key() string   { return c.key }
func (c *recordingCard) Title() string { return c.key }
func (c *recordingCard) Init() tea.Cmd { return nil }
func (c *recordingCard) Sticky() bool  { return c.sticky }
func (c *recordingCard) View(int, int) string {
	return c.key
}

func (c *recordingCard) Update(msg tea.Msg) (Card, tea.Cmd) {
	c.msgs = append(c.msgs, msg)
	return c, c.cmd
}

func (c *recordingCard) endedCount() int {
	n := 0
	for _, msg := range c.msgs {
		if _, ok := msg.(EndedMsg); ok {
			n++
		}
	}
	return n
}

type addressedMarkerMsg struct {
	target Card
}

func (m addressedMarkerMsg) Addressee() Card { return m.target }

type orphanResultMsg struct{}

func TestAddressedMessageReachesCardMissingFromWM(t *testing.T) {
	m := New()
	m.SetSize(100, 30)
	orphan := &recordingCard{
		key: "orphan",
		cmd: func() tea.Msg { return orphanResultMsg{} },
	}

	_, cmd := m.Update(addressedMarkerMsg{target: orphan})
	if cmd == nil {
		t.Fatal("Update returned nil command for missing addressed card")
	}
	if got := cmd(); got != (orphanResultMsg{}) {
		t.Fatalf("command returned %T, want orphanResultMsg", got)
	}
	if len(orphan.msgs) != 1 {
		t.Fatalf("orphan received %d messages, want 1", len(orphan.msgs))
	}
}

type endFixture struct {
	model       *Model
	tile        *recordingCard
	tab1        *recordingCard
	kept        *recordingCard
	flt         *recordingCard
	sheet       *recordingCard
	stickyOv    *recordingCard
	topOv       *recordingCard
	closingTile *recordingCard
}

func buildEndFixture(t *testing.T) endFixture {
	t.Helper()
	m := New()
	m.SetSize(120, 40)
	ws, _ := m.AddWorkspace("1")

	tile := &recordingCard{key: "tile"}
	tab1 := &recordingCard{key: "tab1"}
	kept := &recordingCard{key: "kept"}
	flt := &recordingCard{key: "float"}
	sheet := &recordingCard{key: "sheet"}
	stickyOv := &recordingCard{key: "sticky-overlay", sticky: true}
	topOv := &recordingCard{key: "top-overlay"}
	closingTile := &recordingCard{key: "closing-tile"}

	m.Open(ws, tile)
	m.Open(ws, tab1)
	m.Focus(tab1)
	m.OpenTab(kept)

	m.Open(ws, flt)
	m.Focus(flt)
	m.ToggleFloat()

	m.Attach(tile, sheet)

	m.Open(ws, closingTile)
	m.Close(closingTile)

	m.ShowOverlay(stickyOv)
	m.ShowOverlay(topOv)

	return endFixture{
		model:       m,
		tile:        tile,
		tab1:        tab1,
		kept:        kept,
		flt:         flt,
		sheet:       sheet,
		stickyOv:    stickyOv,
		topOv:       topOv,
		closingTile: closingTile,
	}
}

func TestEndReachesEveryOpenCard(t *testing.T) {
	f := buildEndFixture(t)
	f.model.End(func(c Card) bool { return c == f.kept })

	for _, c := range []*recordingCard{f.tile, f.tab1, f.flt, f.sheet, f.stickyOv, f.topOv} {
		if got := c.endedCount(); got != 1 {
			t.Errorf("card %q received %d EndedMsg, want 1", c.key, got)
		}
	}
	if got := f.kept.endedCount(); got != 0 {
		t.Errorf("kept card received %d EndedMsg, want 0", got)
	}
	if got := f.closingTile.endedCount(); got != 0 {
		t.Errorf("closing tile received %d EndedMsg, want 0", got)
	}

	layout := f.model.Layout()
	if len(layout.Workspaces) != 1 {
		t.Fatalf("workspaces = %d, want 1", len(layout.Workspaces))
	}
	ws := layout.Workspaces[0]
	var keys []string
	for _, tl := range ws.Tiles {
		keys = append(keys, tl.Key)
	}
	for _, fl := range ws.Floats {
		keys = append(keys, fl.Key)
	}
	if !slices.Contains(keys, "tile") || !slices.Contains(keys, "float") {
		t.Fatalf("layout lost non-closing cards after End: tiles=%v floats=%v", ws.Tiles, ws.Floats)
	}
	if len(ws.Groups) != 1 {
		t.Fatalf("layout lost tab group after End: groups=%v", ws.Groups)
	}
	for _, tabs := range ws.Groups {
		if !slices.Equal(tabs, []string{"tab1", "kept"}) {
			t.Fatalf("layout tab group = %v, want [tab1 kept]", tabs)
		}
	}
	if slices.Contains(keys, "closing-tile") {
		t.Fatalf("closing tile should not appear in layout: %v", keys)
	}
}

func TestCardsListsTabsSheetsAndOverlays(t *testing.T) {
	f := buildEndFixture(t)
	cards := f.model.Cards()

	for _, want := range []Card{f.tile, f.tab1, f.kept, f.flt, f.sheet, f.stickyOv, f.topOv} {
		if !slices.Contains(cards, want) {
			t.Errorf("Cards() missing %q", want.Title())
		}
	}
	if slices.Contains(cards, Card(f.closingTile)) {
		t.Error("Cards() should not include closing tile")
	}
	for _, c := range cards {
		if _, isTabs := c.(*Tabs); isTabs {
			t.Errorf("Cards() returned *Tabs container %q instead of its tabs", c.Title())
		}
	}
}
