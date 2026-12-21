package app

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/structpb"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// extensionMessage builds the <extension>.message event an extension posts or edits.
func extensionMessage(t *testing.T, id, text string, edited bool) *agentv1.ExtensionEvent {
	t.Helper()
	payload, err := structpb.NewStruct(map[string]any{"id": id, "text": text, "edited": edited})
	if err != nil {
		t.Fatal(err)
	}
	return &agentv1.ExtensionEvent{Extension: "demo", Name: "demo.message", Event: "message", Payload: payload}
}

// An edit of an extension message replaces its text where it stands, whether it arrives on its own or in the batch a window opens
// with, so the notes after it keep their places and the transcript stays in order.
func TestExtensionMessageEditsStayInPlace(t *testing.T) {
	c := &chat{}
	add := func(n int) {
		for range n {
			c.log.add(entry{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply"}})
		}
	}
	add(3)
	c.applyExtensionEvent(extensionMessage(t, "m", "first", false))
	add(2)
	c.log.note("a note of this window")
	add(5)
	// An edit that lands in the batch a reconnected window opens with is handled as any other edit.
	c.applyExtensionEvent(extensionMessage(t, "m", "second", true))
	if len(c.log.asides) != 2 {
		t.Fatalf("asides = %d, want the extension message and the note", len(c.log.asides))
	}
	if got := c.log.asides[0]; got.after != 3 || !strings.Contains(got.text, "second") || !strings.Contains(got.text, "(edited)") {
		t.Errorf("edited extension message = %+v, want the new text after entry 3 where it was posted", got)
	}
	for i := 1; i < len(c.log.asides); i++ {
		if c.log.asides[i].after < c.log.asides[i-1].after {
			t.Errorf("asides out of order after an edit: %d at %d follows %d at %d", i, c.log.asides[i].after, i-1, c.log.asides[i-1].after)
		}
	}
}

// A window that may write a session nobody holds reports its size, which the server refuses. Once the session names a holder, the
// window reports again, so the window that took the session over by writing to it gives the server its size.
func TestSizeIsReportedAgainWhenTheHolderChanges(t *testing.T) {
	c := &chat{id: "s1"}
	c.log.state = &agentv1.State{Mine: true}
	c.size.wide, c.size.tall = 80, 24
	if !c.unreported() {
		t.Fatal("a window that may write the session and never reported owes the server its size")
	}
	// The report went out while nobody held the session and was refused, which counts as taken.
	c.size.id, c.size.cols, c.size.rows, c.size.holder = c.id, 80, 24, c.log.state.GetHolder()
	if c.unreported() {
		t.Fatal("a report the server already answered for this size and holder was asked for again")
	}
	// The window wrote to the session and holds it now.
	c.log.state = &agentv1.State{Mine: true, Holder: "w1"}
	if !c.unreported() {
		t.Error("the size was not reported again after the session named its holder")
	}
}

// The server names a view by the name of the command that owns it. A view this app opens under one of that command's aliases is
// opened for it, on the chat's profile, and a view this app has no screen for is left to the command's text.
func TestOpenViewFindsTheScreenUnderTheCommandsAlias(t *testing.T) {
	opened := map[string]string{}
	record := func(id string) func(*tui.Kit, string) tea.Cmd {
		return func(_ *tui.Kit, argument string) tea.Cmd {
			opened[id] = argument
			return nil
		}
	}
	var kit *tui.Kit
	screens := []tui.Screen{
		{ID: "probe", Follows: map[string]func(*tui.Kit, string) tea.Cmd{"probe.kit": func(k *tui.Kit, _ string) tea.Cmd {
			kit = k
			return nil
		}}},
		{ID: "keyproxy", Slash: []string{"proxy"}, Open: record("keyproxy")},
	}
	if _, err := tui.New(t.Context(), screens, tui.Options{Directory: t.TempDir(), Settings: map[string]string{"probe.kit": ""}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	if kit == nil {
		t.Fatal("the probe screen did not receive the kit")
	}
	c := &chat{kit: kit, desk: &desk{}, profile: "work", commands: []*slashv1.Command{
		{Name: "egress", Aliases: []string{"proxy"}},
		{Name: "weather"},
	}}
	if _, handled := c.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "egress",
		Argument: "status"}); !handled {
		t.Fatal("the view of /egress was not opened under its alias /proxy")
	}
	if got := opened["keyproxy"]; got != "@work status" {
		t.Errorf("the view of /egress opened with %q, want it on the chat's profile", got)
	}
	if _, handled := c.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "weather"}); handled {
		t.Error("a view this app has no screen for was reported handled, so the command's text would not be shown")
	}
}
