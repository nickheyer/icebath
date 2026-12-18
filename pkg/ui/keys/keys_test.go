package keys

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// unique fails if two actions in the same context share any bound chord.
func unique(t *testing.T, m *Map) {
	t.Helper()
	held := map[string]string{}
	for _, a := range m.Actions() {
		for _, chord := range m.Keys(a.ID) {
			at := a.Context + " " + chord
			if other, taken := held[at]; taken {
				t.Errorf("%s is bound to both %s and %s in context %s", Format(chord), other, a.ID, a.Context)
			}
			held[at] = a.ID
		}
	}
}

func TestAContextHasAKeyOnOneActionOnly(t *testing.T) {
	m := Default()
	if left := m.Refused(); len(left) != 0 {
		t.Fatalf("default actions have conflicts: %+v", left)
	}
	unique(t, m)

	// Default chord already bound by another action's default is skipped.
	left := m.Register(Action{ID: "test.second", Context: Leader, Label: "second", Default: []string{"N", "f9"}})
	if len(left) != 1 || left[0].Holder != "leader.notify.tray" {
		t.Fatalf("conflicting default refusal = %+v, want holder leader.notify.tray", left)
	}
	if got := m.Keys("test.second"); !slices.Equal(got, []string{"f9"}) {
		t.Errorf("keys = %v, want [f9]", got)
	}
	if got := m.Refused(); len(got) != 1 {
		t.Errorf("len(Refused()) = %d, want 1", len(got))
	}
	unique(t, m)

	// Default chord held by a custom binding stays listed in defaults until freed.
	if err := m.Set("test.second", []string{"f8"}); err != nil {
		t.Fatal(err)
	}
	m.Register(Action{ID: "test.third", Context: Leader, Label: "third", Default: []string{"f8"}})
	if got := m.Keys("test.third"); len(got) != 0 {
		t.Errorf("bound conflicting key %v", got)
	}
	unique(t, m)
	if err := m.Set("test.third", []string{"f9"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Set("test.second", []string{"f9"}); err == nil {
		t.Error("Set allowed duplicate chord in same context")
	}
	m.ResetAll()
	unique(t, m)

	// SetDefault rejects conflicting default chords.
	if err := m.SetDefault("test.third", []string{"N"}); err == nil {
		t.Error("SetDefault allowed conflicting default chord")
	}
	m.ResetAll()
	unique(t, m)

	// Re-registered action drops parked custom chords taken by another action in the meantime.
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
			t.Errorf("Button(%q) = false, want true", chord)
		}
	}
	for _, chord := range []string{"a", "ctrl+1", "alt+2", "f1", "enter", "!"} {
		if Button(chord) {
			t.Errorf("Button(%q) = true, want false", chord)
		}
	}
	left := m.Register(Action{ID: "test.number", Context: List, Label: "number", Default: []string{"3", "f9"}})
	if len(left) != 1 || left[0].Holder != "" || !slices.Equal(m.Keys("test.number"), []string{"f9"}) {
		t.Fatalf("default number key: refused = %+v, keys = %v", left, m.Keys("test.number"))
	}
	if err := m.Set("test.number", []string{"7"}); err == nil {
		t.Error("Set allowed number key in non-leader context")
	}
	if why := m.Refuses("test.number", "7"); why == "" {
		t.Error("Refuses allowed number key")
	}
	if why := m.Refuses("test.number", "f7"); why != "" {
		t.Errorf("Refuses(f7) = %q, want empty", why)
	}
	// After the leader, digit keys behave like normal chords.
	if got := m.After(Press("5")); !slices.Equal(got.Targets, []string{"workspace.5"}) {
		t.Errorf("After(5) = %+v, want [workspace.5]", got)
	}
}

func TestAButtonShowsEnterEscYOrNFromItsAction(t *testing.T) {
	m := Default()
	for id, want := range map[string]string{"confirm.yes": "y", "confirm.no": "n", "palette.close": "esc", "palette.pick": "enter",
		"palette": "", "list.down": ""} {
		if got := m.Pressed(id); got != want {
			t.Errorf("Pressed(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestRefuseHookCallingLangKeysDoesNotDeadlock(t *testing.T) {
	m := Default()
	m.Register(Action{ID: "other", Context: Global, Label: "other", Default: []string{"f8"}})
	lang.InstallKeys(m.Display)
	t.Cleanup(func() { lang.InstallKeys(func(string) string { return "" }) })

	var seen string
	m.Register(Action{
		ID:      "test.refuse",
		Context: Global,
		Label:   "refuse",
		Default: []string{"f9"},
		Refuse: func(_ *Map, chord string) string {
			seen = lang.Keys("{key:other}")
			if chord == "f7" {
				return "blocked by " + seen
			}
			return ""
		},
	})
	if err := m.Set("test.refuse", []string{"f7"}); err == nil || !strings.Contains(err.Error(), "f8") {
		t.Fatalf("Set with Refuse calling lang.Keys = %v, want error naming f8", err)
	}
	if seen != "f8" {
		t.Fatalf("lang.Keys expanded to %q, want f8", seen)
	}
	if err := m.Set("test.refuse", []string{"f6"}); err != nil {
		t.Fatalf("Set allowed chord failed: %v", err)
	}
}

func TestLeaderRefusalUsesHumanLabelInsteadOfActionID(t *testing.T) {
	m := Default()
	why := m.Refuses(LeaderID, "ctrl+t")
	if !strings.Contains(why, "reasoning") || strings.Contains(why, "leader.") {
		t.Fatalf("Refuses(leader, ctrl+t) = %q, want label 'reasoning' and no 'leader.'", why)
	}
	err := m.Set(LeaderID, []string{"ctrl+t"})
	if err == nil || !strings.Contains(err.Error(), "reasoning") || strings.Contains(err.Error(), "leader.") {
		t.Fatalf("Set(leader, ctrl+t) = %v, want error naming 'reasoning' and no 'leader.'", err)
	}
}
