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

// A page that read the chat apps of a profile, in the order the apps come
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

// What colors a cell, which says nothing of what the cell says
var colored = regexp.MustCompile("\x1b\\[[0-9;]*m")

// The cells of an app's row as they read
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
	// The apps that wait on the person come first, then those turned on, then those turned off, each in the order the apps come
	if want := []string{"drum", "lantern", "smoke", "pigeon", "horn", "bell", "flag"}; !slices.Equal(names, want) {
		t.Fatalf("the apps are listed as %q", names)
	}
	if want := []string{"Waiting for you", "Waiting for you", "Waiting for you", "On", "On", "On", "Off"}; !slices.Equal(headings, want) {
		t.Fatalf("headings %q", headings)
	}
	for i, a := range p.rows {
		cells, detail := p.cells(a), p.detail(a)
		if len(cells) != 3 || cells[0] != a.GetTitle() || cells[1] == "" || len(detail) == 0 || detail[0] == "" {
			t.Errorf("row %d: cells %q, detail %q", i, cells, detail)
		}
	}
	row := func(name string) *gatewayv1.App { return p.rows[slices.Index(names, name)] }
	if cells := p.read(row("pigeon")); cells[1] != "Connected" || cells[2] != "As Coo" {
		t.Errorf("a connected app shows as %q", cells)
	}
	if detail := strings.Join(p.detail(row("pigeon")), "\n"); !strings.Contains(detail, "Pigeon is connected as Coo, since ") {
		t.Errorf("a connected app is told of as %q", detail)
	}
	if cells := p.read(row("drum")); cells[1] != "Not connected" || cells[2] != "The token was refused" {
		t.Errorf("an app that failed shows as %q", cells)
	}
	if detail := p.detail(row("drum")); len(detail) != 2 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("an app that failed is told of as %q", detail)
	}
	tried := &gatewayv1.App{Title: "Drum", State: gatewayv1.State_STATE_FAILED, Problem: "The token was refused",
		Next: timestamppb.New(time.Now().Add(-time.Minute))}
	if detail := p.detail(tried); len(detail) != 1 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("an app that failed with no try ahead is told of as %q", detail)
	}
	// What a connection waits on the person for stands first, and is all the row says
	if cells := p.read(row("lantern")); cells[1] != "Waits for you" || cells[2] != "Enter the code 1234 on your phone." {
		t.Errorf("an app that waits on the person shows as %q", cells)
	}
	if detail := p.detail(row("lantern")); detail[0] != "Enter the code 1234 on your phone." {
		t.Errorf("an app that waits on the person is told of as %q", detail)
	}
	// An app that is turned off says nothing of what its connection once said
	if cells := p.read(row("flag")); cells[1] != "Off" || cells[2] != "Messages by flag" {
		t.Errorf("an app that is off shows as %q", cells)
	}
	if detail := p.detail(row("flag")); detail[0] != "Messages by flag." || strings.Contains(strings.Join(detail, "\n"), "old note") {
		t.Errorf("an app that is off is told of as %q", detail)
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
	// What can be done with each kind of app, and with none in hand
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
	if intro := p.intro(); len(intro) != 1 || colored.ReplaceAllString(intro[0], "") != "1 chat app connected, of 6 apps turned on." {
		t.Errorf("intro %q", intro)
	}
	// A profile with every app turned off is told what to do, and nothing is listed before the first read
	for _, a := range p.apps {
		a.State = gatewayv1.State_STATE_OFF
	}
	if intro := p.intro(); len(intro) != 1 || !strings.Contains(intro[0], "No chat app is turned on yet.") {
		t.Errorf("intro %q", intro)
	}
	p.loaded = false
	if rows := p.order(); rows != nil {
		t.Errorf("rows before the first read: %+v", rows)
	}
}
