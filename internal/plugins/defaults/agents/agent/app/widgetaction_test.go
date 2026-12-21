package app

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	extensionsapp "github.com/nickheyer/icebath/v2/internal/extensions/app"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// TestOpenViewHandsAWidgetItsArgumentAsTyped verifies that a view a command asks for opens on the profile the chat is on, while an
// extension widget, whose argument goes to the extension, gets the argument the command was given and no profile in front of it.
func TestOpenViewHandsAWidgetItsArgumentAsTyped(t *testing.T) {
	opened := map[string]string{}
	record := func(id string) func(*tui.Kit, string) tea.Cmd {
		return func(_ *tui.Kit, argument string) tea.Cmd {
			opened[id] = argument
			return nil
		}
	}
	var kit *tui.Kit
	widget := extensionsapp.Screen + ".widget:demo-ext:panel-key"
	screens := []tui.Screen{
		{ID: "probe", Follows: map[string]func(*tui.Kit, string) tea.Cmd{"probe.kit": func(k *tui.Kit, _ string) tea.Cmd {
			kit = k
			return nil
		}}},
		{ID: "cronview", Slash: []string{"cron"}, Open: record("cronview")},
		{ID: widget, Slash: []string{"panel"}, Open: record(widget)},
	}
	if _, err := tui.New(t.Context(), screens, tui.Options{Directory: t.TempDir(), Settings: map[string]string{"probe.kit": ""}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	if kit == nil {
		t.Fatal("the probe screen did not receive the kit")
	}
	if !extensionsapp.Widget(widget) || extensionsapp.Widget("cronview") {
		t.Fatal("extensionsapp.Widget does not tell a widget's screen from another screen")
	}
	c := &chat{kit: kit, desk: &desk{}, profile: "work"}

	if _, handled := c.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "panel",
		Argument: "deploy now"}); !handled {
		t.Fatal("the widget view was not opened")
	}
	if got := opened[widget]; got != "deploy now" {
		t.Errorf("widget opened with %q, want the argument as typed", got)
	}
	if _, handled := c.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "panel"}); !handled {
		t.Fatal("the bare widget view was not opened")
	}
	if got := opened[widget]; got != "" {
		t.Errorf("bare widget opened with %q, want no argument", got)
	}
	if _, handled := c.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "cron",
		Argument: "list"}); !handled {
		t.Fatal("the cron view was not opened")
	}
	if got := opened["cronview"]; got != "@work list" {
		t.Errorf("cron view opened with %q, want it on the chat's profile", got)
	}
}
