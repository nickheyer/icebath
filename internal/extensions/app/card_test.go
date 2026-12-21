package app

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// TestKeysAreNamedInTheProtocolVocabulary pins the names a widget is sent for the keys whose terminal name differs from the name
// protocolv1.Key documents, and that a modifier stays a flag rather than part of the name.
func TestKeysAreNamedInTheProtocolVocabulary(t *testing.T) {
	cases := []struct {
		press tea.KeyPressMsg
		name  string
	}{
		{tea.KeyPressMsg{Code: tea.KeyPgDown}, "pgdn"},
		{tea.KeyPressMsg{Code: tea.KeyKpPgDown}, "pgdn"},
		{tea.KeyPressMsg{Code: tea.KeyPgUp}, "pgup"},
		{tea.KeyPressMsg{Code: tea.KeyEscape}, "esc"},
		{tea.KeyPressMsg{Code: tea.KeyEnter}, "enter"},
		{tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}, "space"},
		{tea.KeyPressMsg{Code: tea.KeyF12}, "f12"},
		{tea.KeyPressMsg{Code: tea.KeyKpPlus, Text: "+"}, "+"},
		{tea.KeyPressMsg{Code: tea.KeyKpMultiply, Text: "*"}, "*"},
		{tea.KeyPressMsg{Code: 'a', ShiftedCode: 'A', Text: "A", Mod: tea.ModShift}, "a"},
		{tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}, "c"},
	}
	for _, tc := range cases {
		if got := keyOf(tc.press).GetName(); got != tc.name {
			t.Errorf("keyOf(%v).Name = %q, want %q", tc.press, got, tc.name)
		}
	}
	shifted := keyOf(tea.KeyPressMsg{Code: 'a', ShiftedCode: 'A', Text: "A", Mod: tea.ModShift})
	if !shifted.GetShift() || shifted.GetText() != "A" {
		t.Errorf("keyOf(shift+a) = %+v, want shift set and text A", shifted)
	}
	if ctrl := keyOf(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); !ctrl.GetCtrl() {
		t.Errorf("keyOf(ctrl+c) = %+v, want ctrl set", ctrl)
	}
}

// TestPasteReachesTheWidgetMarkedAsPaste verifies a paste into an input widget is sent as one key marked paste, so the widget can tell
// pasted text from a key press.
func TestPasteReachesTheWidgetMarkedAsPaste(t *testing.T) {
	card := &widgetCard{spec: &protocolv1.Widget{Input: true}}
	card.Update(tea.PasteMsg{Content: "pasted text"})
	if len(card.pending) != 1 {
		t.Fatalf("pending keys = %d, want 1", len(card.pending))
	}
	if key := card.pending[0]; !key.GetPaste() || key.GetText() != "pasted text" {
		t.Errorf("pasted key = %+v, want paste set and the pasted text", key)
	}
}
