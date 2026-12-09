package app

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// read returns a page loaded with the chat apps for a profile, in server order
func read() *page {
	now := time.Now()
	return &page{kit: &tui.Kit{Env: &cards.Env{Theme: theme.Plain()}}, loaded: true, apps: []*gatewayv1.App{
		{Name: "flag", Title: "Flag", About: "Messages by flag", State: gatewayv1.State_STATE_OFF, Note: "an old note", Section: "gateway.flag"},
		{Name: "pigeon", Title: "Pigeon", About: "Messages by pigeon", State: gatewayv1.State_STATE_CONNECTED, Account: "Coo",
			Since: timestamppb.New(now.Add(-time.Hour)), Section: "gateway.pigeon"},
		{Name: "drum", Title: "Drum", State: gatewayv1.State_STATE_FAILED, Problem: "The token was refused",
			Next: timestamppb.New(now.Add(time.Minute)), Section: "gateway.drum"},
		{Name: "lantern", Title: "Lantern", State: gatewayv1.State_STATE_CONNECTING, Note: "Enter the code 1234 on your phone.", Section: "gateway.lantern"},
		{Name: "horn", Title: "Horn", State: gatewayv1.State_STATE_ELSEWHERE, Section: "gateway.horn"},
		{Name: "smoke", Title: "Smoke", State: gatewayv1.State_STATE_INCOMPLETE, Section: "gateway.smoke"},
		{Name: "bell", Title: "Bell", State: gatewayv1.State_STATE_CONNECTING, Section: "gateway.bell"},
	}}
}

// colored matches the color escape sequences in a cell. Those sequences are not part of the cell text.
var colored = regexp.MustCompile("\x1b\\[[0-9;]*m")

// read returns the cells in the row for app a, with the color escape sequences removed
func (p *page) read(a *gatewayv1.App) []string {
	cells := p.cells(a)
	for i := range cells {
		cells[i] = colored.ReplaceAllString(cells[i], "")
	}
	return cells
}

func actions(hints []wm.Hint) []string {
	var out []string
	for _, hint := range hints {
		out = append(out, hint.Action)
	}
	return out
}

func TestRowsOfTheChatApps(t *testing.T) {
	p := read()
	p.rows = p.order()
	var names, headings []string
	for _, a := range p.rows {
		names, headings = append(names, a.GetName()), append(headings, heading(a))
	}
	// The apps that wait on the user come first, then those turned on, then those turned off, each in the order the apps come
	if want := []string{"drum", "lantern", "smoke", "pigeon", "horn", "bell", "flag"}; !slices.Equal(names, want) {
		t.Fatalf("the apps are listed as %q", names)
	}
	if want := []string{"Waiting for you", "Waiting for you", "Waiting for you", "On", "On", "On", "Off"}; !slices.Equal(headings, want) {
		t.Fatalf("headings %q", headings)
	}
	for i, a := range p.rows {
		cells, detail, known := p.cells(a), p.detail(a), facts(a)
		if len(cells) != 3 || cells[0] != a.GetTitle() || cells[1] == "" || len(known) == 0 && (len(detail) == 0 || detail[0] == "") {
			t.Errorf("row %d: cells %q, detail %q, facts %q", i, cells, detail, known)
		}
	}
	row := func(name string) *gatewayv1.App { return p.rows[slices.Index(names, name)] }
	if cells := p.read(row("pigeon")); cells[1] != "Connected" || cells[2] != "As Coo" {
		t.Errorf("a connected app shows as %q", cells)
	}
	if known := facts(row("pigeon")); len(known) != 2 || known[0].Value != "Coo" || known[1].Value == "" {
		t.Errorf("a connected app's facts are %q", known)
	}
	if cells := p.read(row("drum")); cells[1] != "Not connected" || cells[2] != "The token was refused" {
		t.Errorf("an app that failed shows as %q", cells)
	}
	if detail := p.detail(row("drum")); len(detail) != 2 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("an app that failed is described as %q", detail)
	}
	tried := &gatewayv1.App{Title: "Drum", State: gatewayv1.State_STATE_FAILED, Problem: "The token was refused",
		Next: timestamppb.New(time.Now().Add(-time.Minute))}
	if detail := p.detail(tried); len(detail) != 1 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("an app that failed with no retry ahead is described as %q", detail)
	}
	// The note about what the connection needs from the user fills the third cell and the first detail line
	if cells := p.read(row("lantern")); cells[1] != "Waits for you" || cells[2] != "Enter the code 1234 on your phone." {
		t.Errorf("an app that waits on the user shows as %q", cells)
	}
	if detail := p.detail(row("lantern")); detail[0] != "Enter the code 1234 on your phone." {
		t.Errorf("an app that waits on the user is described as %q", detail)
	}
	// An app that is turned off hides the note from its last connection
	if cells := p.read(row("flag")); cells[1] != "Off" || cells[2] != "Messages by flag" {
		t.Errorf("an app that is off shows as %q", cells)
	}
	if detail := p.detail(row("flag")); detail[0] != "Messages by flag." || strings.Contains(strings.Join(detail, "\n"), "old note") {
		t.Errorf("an app that is off is described as %q", detail)
	}
	if cells := p.read(row("smoke")); cells[1] != "Not set up" {
		t.Errorf("an app that lacks something shows as %q", cells)
	}
	if cells := p.read(row("horn")); cells[1] != "Run elsewhere" {
		t.Errorf("an app another icebath connects shows as %q", cells)
	}
	if cells := p.read(row("bell")); cells[1] != "Connecting" {
		t.Errorf("an app being connected shows as %q", cells)
	}
	// Each kind of app offers its own actions. With no row selected, the page offers only the actions for the whole page
	for name, want := range map[string][]string{
		"pigeon": {"hub.use", "chatapps.connect", "chatapps.turn", "chatapps.people"},
		"drum":   {"hub.use", "chatapps.connect", "chatapps.turn", "chatapps.people"},
		"horn":   {"hub.use", "chatapps.turn", "chatapps.people"},
		"smoke":  {"hub.use", "chatapps.turn", "chatapps.people"},
		"flag":   {"hub.use", "chatapps.turn", "chatapps.people"},
	} {
		if got := actions(p.hints(slices.Index(names, name))); !slices.Equal(got, want) {
			t.Errorf("%s offers %q, want %q", name, got, want)
		}
	}
	if got := actions(p.hints(-1)); !slices.Equal(got, []string{"chatapps.people"}) {
		t.Errorf("no row offers %q", got)
	}
	if status := p.status(); status != "1 connected · 6 turned on" {
		t.Errorf("status %q", status)
	}
	// A profile with every app turned off shows the status None turned on, and the page has no rows before the first read
	for _, a := range p.apps {
		a.State = gatewayv1.State_STATE_OFF
	}
	if status := p.status(); status != "None turned on" {
		t.Errorf("status %q", status)
	}
	p.loaded = false
	if rows := p.order(); rows != nil {
		t.Errorf("rows before the first read: %+v", rows)
	}
}
