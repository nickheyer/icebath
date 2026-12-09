package keys

import (
	"slices"
	"testing"
)

// unique fails the test for every key that two actions in the same context share.
func unique(t *testing.T, m *Map) {
	t.Helper()
	held := map[string]string{}
	for _, a := range m.Actions() {
		for _, chord := range m.Keys(a.ID) {
			at := a.Context + " " + chord
			if other, taken := held[at]; taken {
				t.Errorf("%s is on both %s and %s in the context %s", Format(chord), other, a.ID, a.Context)
			}
			held[at] = a.ID
		}
	}
}

func TestAContextHasAKeyOnOneActionOnly(t *testing.T) {
	m := Default()
	if left := m.Refused(); len(left) != 0 {
		t.Fatalf("the built-in actions collide: %+v", left)
	}
	unique(t, m)

	// A default key that another action has by default is left out of the later action, in its defaults too
	left := m.Register(Action{ID: "test.second", Context: Leader, Label: "second", Default: []string{"N", "f9"}})
	if len(left) != 1 || left[0].Holder != "leader.notify.tray" {
		t.Fatalf("a taken default was refused as %+v, want one refusal for the notifications' key", left)
	}
	if got := m.Keys("test.second"); !slices.Equal(got, []string{"f9"}) {
		t.Errorf("the later action has the keys %v, want f9 only", got)
	}
	if got := m.Refused(); len(got) != 1 {
		t.Errorf("the registry remembers %d refused keys, want 1", len(got))
	}
	unique(t, m)

	// A default key that another action has through a user's own bind stays a default, unbound until the key is free
	if err := m.Set("test.second", []string{"f8"}); err != nil {
		t.Fatal(err)
	}
	m.Register(Action{ID: "test.third", Context: Leader, Label: "third", Default: []string{"f8"}})
	if got := m.Keys("test.third"); len(got) != 0 {
		t.Errorf("an action took the key %v that another action binds", got)
	}
	unique(t, m)
	if err := m.Set("test.third", []string{"f9"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Set("test.second", []string{"f9"}); err == nil {
		t.Error("a bind put one key on two actions in the same context")
	}
	m.ResetAll()
	unique(t, m)

	// Changed defaults never put a key on two actions either
	if err := m.SetDefault("test.third", []string{"N"}); err == nil {
		t.Error("a new default took a key that another action has by default")
	}
	m.ResetAll()
	unique(t, m)

	// An action that left with its own keys comes back without a key that another action took in the meantime
	if err := m.Set("test.second", []string{"f7"}); err != nil {
		t.Fatal(err)
	}
	m.Remove("test.second")
	if err := m.Set("test.third", []string{"f7"}); err != nil {
		t.Fatal(err)
	}
	m.Register(Action{ID: "test.second", Context: Leader, Label: "second", Default: []string{"f9"}})
	unique(t, m)
}

func TestNumberKeysBelongToButtons(t *testing.T) {
	m := Default()
	for _, chord := range []string{"0", "1", "9"} {
		if !Button(chord) {
			t.Errorf("%s is not a button's key", chord)
		}
	}
	for _, chord := range []string{"a", "ctrl+1", "alt+2", "f1", "enter", "!"} {
		if Button(chord) {
			t.Errorf("%s is a button's key", chord)
		}
	}
	left := m.Register(Action{ID: "test.number", Context: List, Label: "number", Default: []string{"3", "f9"}})
	if len(left) != 1 || left[0].Holder != "" || !slices.Equal(m.Keys("test.number"), []string{"f9"}) {
		t.Fatalf("a number key by default was refused as %+v and left the keys %v", left, m.Keys("test.number"))
	}
	if err := m.Set("test.number", []string{"7"}); err == nil {
		t.Error("a window action took a number key")
	}
	if why := m.Refuses("test.number", "7"); why == "" {
		t.Error("a number key is not refused with a reason")
	}
	if why := m.Refuses("test.number", "f7"); why != "" {
		t.Errorf("f7 is refused because %s", why)
	}
	// After the leader a number is a key like any other
	if got := m.After(Press("5")); !slices.Equal(got.Targets, []string{"workspace.5"}) {
		t.Errorf("5 after the leader asks for %+v", got)
	}
}

func TestAButtonShowsEnterEscYOrNFromItsAction(t *testing.T) {
	m := Default()
	for id, want := range map[string]string{"confirm.yes": "y", "confirm.no": "n", "palette.close": "esc", "palette.pick": "enter",
		"palette": "", "list.down": ""} {
		if got := m.Pressed(id); got != want {
			t.Errorf("the button for %s shows %q, want %q", id, got, want)
		}
	}
}
