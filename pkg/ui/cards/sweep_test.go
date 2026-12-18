package cards

import (
	"math"
	"reflect"
	"strconv"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// worded is a card that is all text, telling nothing about its rows.
type worded struct{}

func (worded) Title() string                       { return "worded" }
func (worded) Init() tea.Cmd                       { return nil }
func (w worded) Update(tea.Msg) (wm.Card, tea.Cmd) { return w, nil }
func (worded) View(int, int) string                { return "" }

// TestCardsTellTheirTextFromTheirRails verifies the runs of text the shared cards report for a sweep: a page's body rows run from
// past their margin to short of the scrollbar rail and its footer rows are whole, a card that tells nothing is text from edge to
// edge, and the steps and hub cards pass on what the card they show tells.
func TestCardsTellTheirTextFromTheirRails(t *testing.T) {
	km := keys.Default()
	RegisterHubKeys(km)
	env := &Env{Theme: theme.Plain(), Keys: km}
	lines := make([]string, 40)
	for i := range lines {
		lines[i] = "line " + strconv.Itoa(i)
	}
	page := NewPage(env, PageSpec{Title: "page", Lines: func(int) []string { return lines }})
	const w, h = 60, 12
	page.View(w, h)
	if !page.bar || page.h <= 0 || page.sight <= 0 {
		t.Fatalf("page of %d lines in %d rows laid no rail: bar=%v h=%d sight=%d", len(lines), h, page.bar, page.h, page.sight)
	}
	body := []wm.Span{{From: space.Lead, To: w - space.Rail}}
	if got := page.Sweeps(0, nil); !reflect.DeepEqual(got, body) {
		t.Errorf("text in a page's first body row = %v, want %v", got, body)
	}
	if got := page.Sweeps(min(page.h, page.sight)-1, nil); !reflect.DeepEqual(got, body) {
		t.Errorf("text in a page's last body row = %v, want %v", got, body)
	}
	whole := []wm.Span{{From: 0, To: math.MaxInt}}
	if got := page.Sweeps(h-1, nil); !reflect.DeepEqual(got, whole) {
		t.Errorf("text in a page's footer row = %v, want the whole row", got)
	}
	// Runs are appended to what the caller already holds.
	if got := page.Sweeps(0, []wm.Span{{From: 90, To: 95}}); len(got) != 2 || got[1] != body[0] {
		t.Errorf("text appended to held runs = %v", got)
	}
	if got := sweepsOf(worded{}, 3, nil); !reflect.DeepEqual(got, whole) {
		t.Errorf("text in a row of a card that tells none = %v, want the whole row", got)
	}
	if got := sweepsOf(page, 0, nil); !reflect.DeepEqual(got, body) {
		t.Errorf("text in a row of a card that tells its own = %v, want %v", got, body)
	}
	// A hub with nothing built is all text rather than a fault.
	var none *Hub
	if got := none.Sweeps(0, nil); !reflect.DeepEqual(got, whole) {
		t.Errorf("text in a row of no hub = %v, want the whole row", got)
	}
	// A detail pane has a rail beside its rows only while it scrolls.
	pane := &detailPane{top: 5, rows: 3, total: 9}
	for y, want := range map[int]bool{4: false, 5: true, 7: true, 8: false} {
		if got := pane.railed(y); got != want {
			t.Errorf("rail beside row %d of a scrolling detail pane = %v, want %v", y, got, want)
		}
	}
	if pane.total = 2; pane.railed(5) {
		t.Error("a detail pane that fits has a rail beside its rows")
	}
}
