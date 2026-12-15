package app

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// read returns a page loaded with sample chat apps in server order.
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

// colored strips ANSI escape sequences from rendered cells.
var colored = regexp.MustCompile("\x1b\\[[0-9;]*m")

// read returns the plain text cells for app a.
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

func TestChatAppRows(t *testing.T) {
	p := read()
	p.rows = p.order()
	var names, headings []string
	for _, a := range p.rows {
		names, headings = append(names, a.GetName()), append(headings, heading(a))
	}
	// Apps needing attention appear first, then enabled apps, then disabled apps, preserving server order within each group.
	if want := []string{"drum", "lantern", "smoke", "pigeon", "horn", "bell", "flag"}; !slices.Equal(names, want) {
		t.Fatalf("ordered apps = %q, want %q", names, want)
	}
	if want := []string{"Needs attention", "Needs attention", "Needs attention", "On", "On", "On", "Off"}; !slices.Equal(headings, want) {
		t.Fatalf("headings = %q, want %q", headings, want)
	}
	for i, a := range p.rows {
		cells, detail, known := p.cells(a), p.detail(a), facts(a)
		if len(cells) != 3 || cells[0] != a.GetTitle() || cells[1] == "" || len(known) == 0 && (len(detail) == 0 || detail[0] == "") {
			t.Errorf("row %d: cells %q, detail %q, facts %q", i, cells, detail, known)
		}
	}
	row := func(name string) *gatewayv1.App { return p.rows[slices.Index(names, name)] }
	if cells := p.read(row("pigeon")); cells[1] != "Connected" || cells[2] != "Account: Coo" {
		t.Errorf("connected app cells = %q", cells)
	}
	if known := facts(row("pigeon")); len(known) != 2 || known[0].Value != "Coo" || known[1].Value == "" {
		t.Errorf("connected app facts = %q", known)
	}
	if cells := p.read(row("drum")); cells[1] != "Not connected" || cells[2] != "The token was refused" {
		t.Errorf("failed app cells = %q", cells)
	}
	if detail := p.detail(row("drum")); len(detail) != 2 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("failed app detail = %q", detail)
	}
	tried := &gatewayv1.App{Title: "Drum", State: gatewayv1.State_STATE_FAILED, Problem: "The token was refused",
		Next: timestamppb.New(time.Now().Add(-time.Minute))}
	if detail := p.detail(tried); len(detail) != 1 || !strings.Contains(detail[0], "The token was refused.") {
		t.Errorf("failed app without upcoming retry detail = %q", detail)
	}
	// User action notes override the subtitle cell and appear as the first detail line.
	if cells := p.read(row("lantern")); cells[1] != "Action needed" || cells[2] != "Enter the code 1234 on your phone." {
		t.Errorf("action-needed app cells = %q", cells)
	}
	if detail := p.detail(row("lantern")); detail[0] != "Enter the code 1234 on your phone." {
		t.Errorf("action-needed app detail = %q", detail)
	}
	// Disabled apps hide stale notes from previous connections.
	if cells := p.read(row("flag")); cells[1] != "Off" || cells[2] != "Messages by flag" {
		t.Errorf("disabled app cells = %q", cells)
	}
	if detail := p.detail(row("flag")); detail[0] != "Messages by flag." || strings.Contains(strings.Join(detail, "\n"), "old note") {
		t.Errorf("disabled app detail = %q", detail)
	}
	if cells := p.read(row("smoke")); cells[1] != "Not set up" {
		t.Errorf("incomplete app cells = %q", cells)
	}
	if cells := p.read(row("horn")); cells[1] != "Running elsewhere" {
		t.Errorf("elsewhere app cells = %q", cells)
	}
	if cells := p.read(row("bell")); cells[1] != "Connecting" {
		t.Errorf("connecting app cells = %q", cells)
	}
	// Verify per-state row actions and unselected page actions.
	for name, want := range map[string][]string{
		"pigeon": {"hub.use", "chatapps.connect", "chatapps.turn", "chatapps.people"},
		"drum":   {"hub.use", "chatapps.connect", "chatapps.turn", "chatapps.people"},
		"horn":   {"hub.use", "chatapps.turn", "chatapps.people"},
		"smoke":  {"hub.use", "chatapps.turn", "chatapps.people"},
		"flag":   {"hub.use", "chatapps.turn", "chatapps.people"},
	} {
		if got := actions(p.hints(slices.Index(names, name))); !slices.Equal(got, want) {
			t.Errorf("%s hints = %q, want %q", name, got, want)
		}
	}
	if got := actions(p.hints(-1)); !slices.Equal(got, []string{"chatapps.people"}) {
		t.Errorf("unselected hints = %q", got)
	}
	if status := p.status(); status != "1 connected · 6 enabled" {
		t.Errorf("status = %q", status)
	}
	// Verify status when all apps are disabled and empty rows before initial load.
	for _, a := range p.apps {
		a.State = gatewayv1.State_STATE_OFF
	}
	if status := p.status(); status != "None enabled" {
		t.Errorf("status = %q", status)
	}
	p.loaded = false
	if rows := p.order(); rows != nil {
		t.Errorf("rows before initial load = %+v, want nil", rows)
	}
}

type stubGatewayClient struct {
	gatewayv1connect.GatewayServiceClient
	turns int
	err   error
}

func (s *stubGatewayClient) Turn(context.Context, *gatewayv1.TurnRequest) (*gatewayv1.TurnResponse, error) {
	s.turns++
	return &gatewayv1.TurnResponse{}, s.err
}

func (s *stubGatewayClient) List(context.Context, *gatewayv1.ListRequest) (*gatewayv1.ListResponse, error) {
	return &gatewayv1.ListResponse{}, nil
}

// expand runs cmd and recursively unpacks any tea.BatchMsg into individual messages.
func expand(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, expand(sub)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

// applyAsync executes an async command returned by tui.Async, runs its UI closure, and returns all emitted messages.
func applyAsync(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected non-nil command from turn")
	}
	msg := cmd()
	if msg == nil {
		t.Fatal("expected async apply message, got nil")
	}
	fn := reflect.ValueOf(msg)
	if fn.Kind() != reflect.Func {
		t.Fatalf("expected apply function message, got %T", msg)
	}
	results := fn.Call(nil)
	if len(results) != 1 || results[0].IsNil() {
		return nil
	}
	applied, ok := results[0].Interface().(tea.Cmd)
	if !ok {
		t.Fatalf("expected tea.Cmd from apply closure, got %T", results[0].Interface())
	}
	return expand(applied)
}

func hasMsg(msgs []tea.Msg, want tea.Msg) bool {
	if target, ok := want.(wm.Intent); ok {
		for _, msg := range msgs {
			if got, ok := msg.(wm.Intent); ok && got == target {
				return true
			}
		}
		return false
	}
	for _, msg := range msgs {
		if reflect.DeepEqual(msg, want) {
			return true
		}
	}
	return false
}

func TestTurnRoutesOnServerReply(t *testing.T) {
	var kit *tui.Kit
	var openedSettings string
	if _, err := tui.New(t.Context(), []tui.Screen{
		{
			ID: "probe",
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				"probe": func(k *tui.Kit, _ string) tea.Cmd {
					kit = k
					return nil
				},
			},
		},
		{
			ID: configapp.Settings,
			Open: func(_ *tui.Kit, arg string) tea.Cmd {
				openedSettings = arg
				return nil
			},
		},
	}, tui.Options{Settings: map[string]string{"probe": "1"}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	list := cards.NewList(kit.Env, cards.ListSpec{Columns: []render.Column{{}}})
	hub := cards.NewHub(kit.Env, Screen, list, func() (int, int) { return 100, 40 })
	app := &gatewayv1.App{Name: "telegram", Title: "Telegram", State: gatewayv1.State_STATE_OFF, Section: "gateway.telegram"}
	gw := &stubGatewayClient{}
	p := &page{kit: kit, hub: hub, list: list, service: gw}

	// Missing credentials (FailedPrecondition): clears spinner, opens settings, shows no error toast.
	precond := connect.NewError(connect.CodeFailedPrecondition, "Configure Telegram credentials in /settings gateway.telegram before enabling it.")
	gw.err = precond
	msgs := applyAsync(t, p.turn(app))
	if gw.turns != 1 {
		t.Fatalf("Turn calls = %d, want 1", gw.turns)
	}
	if hub.Waiting() {
		t.Fatal("hub.Waiting() = true after FailedPrecondition, want false")
	}
	if !hasMsg(msgs, hub.Leave()()) {
		t.Fatalf("messages %#v missing hub.Leave() dismissal", msgs)
	}
	if hasMsg(msgs, wm.Notify(lang.Reason(precond), wm.Error)()) {
		t.Fatalf("messages %#v unexpectedly included failure toast on FailedPrecondition", msgs)
	}
	if openedSettings != "gateway.telegram" {
		t.Fatalf("opened settings = %q, want %q", openedSettings, "gateway.telegram")
	}

	// Success: clears spinner, reports done toast, and does not open settings.
	openedSettings = ""
	gw.err = nil
	msgs = applyAsync(t, p.turn(app))
	if gw.turns != 2 {
		t.Fatalf("Turn calls = %d, want 2", gw.turns)
	}
	if hub.Waiting() {
		t.Fatal("hub.Waiting() = true after success, want false")
	}
	if !hasMsg(msgs, wm.Notify("Telegram enabled.", wm.Success)()) {
		t.Fatalf("messages %#v missing done toast", msgs)
	}
	if openedSettings != "" {
		t.Fatalf("opened settings = %q on success, want empty", openedSettings)
	}

	// Other server error: clears spinner, shows failure toast, and does not open settings.
	otherErr := connect.NewError(connect.CodeUnavailable, "gateway unavailable")
	gw.err = otherErr
	msgs = applyAsync(t, p.turn(app))
	if gw.turns != 3 {
		t.Fatalf("Turn calls = %d, want 3", gw.turns)
	}
	if hub.Waiting() {
		t.Fatal("hub.Waiting() = true after error, want false")
	}
	if !hasMsg(msgs, wm.Notify(lang.Reason(otherErr), wm.Error)()) {
		t.Fatalf("messages %#v missing failure toast", msgs)
	}
	if openedSettings != "" {
		t.Fatalf("opened settings = %q on error, want empty", openedSettings)
	}
}
