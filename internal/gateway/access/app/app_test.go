package app

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// A page that read the people of a profile with one app connected and one not
func read() *page {
	now := time.Now()
	return &page{kit: &tui.Kit{Env: &cards.Env{Theme: theme.Plain()}}, loaded: true, listed: &accessv1.ListResponse{
		Apps: []*accessv1.App{{Name: "telegram", Title: "Telegram", Summary: "Strangers get a pairing code.", On: true},
			{Name: "slack", Title: "Slack", Summary: "Only the people let in are answered."}},
		Pending: []*accessv1.Pairing{{Id: "00112233aabbccdd", Platform: "telegram", User: "111", Name: "Ann", Aliases: []string{"@ann"},
			Asked: timestamppb.New(now.Add(-5 * time.Minute)), Expires: timestamppb.New(now.Add(55 * time.Minute))}},
		Approved: []*accessv1.Person{
			{Platform: "telegram", User: "222", Name: "Bo", At: timestamppb.New(now.Add(-time.Hour)), Origin: accessv1.Origin_ORIGIN_APPROVED},
			{Platform: "slack", User: "U123", Origin: accessv1.Origin_ORIGIN_LISTED},
			{User: "555", Origin: accessv1.Origin_ORIGIN_SHARED}},
		Blocked: []*accessv1.Person{{Platform: "telegram", User: "666", Name: "Mal"}},
	}}
}

func actions(hints []wm.Hint) []string {
	var out []string
	for _, hint := range hints {
		out = append(out, hint.Action)
	}
	return out
}

func TestRowsOfThePeople(t *testing.T) {
	p := read()
	p.rows = p.order()
	var headings []string
	for _, r := range p.rows {
		headings = append(headings, heading(r))
	}
	want := []string{"Waiting to be let in", "Let in", "Let in", "Let in", "Blocked", "More", "More", "More", "More"}
	if !slices.Equal(headings, want) {
		t.Fatalf("headings %q", headings)
	}
	for i, r := range p.rows {
		cells, detail := p.cells(r), p.detail(r)
		if len(cells) != 3 || cells[0] == "" || len(detail) == 0 || detail[0] == "" {
			t.Errorf("row %d: cells %q, detail %q", i, cells, detail)
		}
	}
	if cells := p.cells(p.rows[0]); cells[0] != "Ann" || !strings.Contains(cells[1], "Telegram") || !strings.Contains(cells[2], "Asked") {
		t.Errorf("a stranger shows as %q", cells)
	}
	if detail := strings.Join(p.detail(p.rows[0]), "\n"); !strings.Contains(detail, "Ann with the id 111 wrote on Telegram") ||
		!strings.Contains(detail, "The code runs out in") || !strings.Contains(detail, "Also known as @ann.") {
		t.Errorf("a stranger is told of as %q", detail)
	}
	if cells := p.cells(p.rows[3]); cells[0] != "555" || !strings.Contains(cells[1], "Every chat app") {
		t.Errorf("someone listed for every app shows as %q", cells)
	}
	// What can be done with each kind of row, and with none in hand
	for i, want := range [][]string{
		{"pairing.approve", "hub.remove", "pairing.block", "pairing.code", "hub.add"},
		{"hub.use", "hub.remove", "pairing.block", "pairing.code", "hub.add"},
		{"hub.use", "hub.remove", "pairing.block", "pairing.code", "hub.add"},
		{"hub.use", "pairing.code", "hub.add"},
		{"hub.remove", "pairing.code", "hub.add"},
		{"hub.use", "pairing.code", "hub.add"},
	} {
		if got := actions(p.hints(i)); !slices.Equal(got, want) {
			t.Errorf("row %d offers %q, want %q", i, got, want)
		}
	}
	if got := actions(p.hints(-1)); !slices.Equal(got, []string{"pairing.code", "hub.add"}) {
		t.Errorf("no row offers %q", got)
	}
	if intro := p.intro(); len(intro) != 1 || !strings.HasPrefix(intro[0], "Telegram: ") {
		t.Errorf("intro %q", intro)
	}
	// Nothing waits, so nothing is there to clear, and a profile that connects no app is told where to set one up
	p.listed.Pending, p.listed.Apps[0].On = nil, false
	if rows := p.order(); slices.ContainsFunc(rows, func(r row) bool { return r.clear }) {
		t.Error("a row clears codes when none waits")
	}
	if intro := p.intro(); len(intro) != 1 || !strings.Contains(intro[0], "No chat app is connected yet.") {
		t.Errorf("intro %q", intro)
	}
	p.loaded = false
	if rows := p.order(); rows != nil {
		t.Errorf("rows before the first read: %+v", rows)
	}
}
