package keys

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// pair returns two distinct bound actions in the same context without Refuse hooks.
func pair(t *testing.T, m *Map) (Action, Action) {
	for i, a := range m.Actions() {
		for _, b := range m.Actions()[i+1:] {
			if a.Context == b.Context && a.Refuse == nil && b.Refuse == nil && len(m.Keys(a.ID)) > 0 && len(m.Keys(b.ID)) > 0 {
				return a, b
			}
		}
	}
	t.Fatal("expected two bound actions in the same context")
	return Action{}, Action{}
}

func TestAKeymapReadBackChangesNothing(t *testing.T) {
	m := Default()
	if changed, err := m.Read(m.File(false)); err != nil || changed != 0 {
		t.Fatalf("round-trip File/Read changed %d bindings, err = %v", changed, err)
	}
	if !strings.HasPrefix(string(m.File(false)), "# icebath key bindings") {
		t.Fatal("missing keymap header comment")
	}
}

func TestAChangedKeyGoesToAnotherComputer(t *testing.T) {
	here, there := Default(), Default()
	a, _ := pair(t, here)
	if err := here.Set(a.ID, []string{"ctrl+alt+f12"}); err != nil {
		t.Fatal(err)
	}
	shared := string(here.File(true))
	if !strings.Contains(shared, `"`+a.ID+`"`) || strings.Count(shared, "\n\"") != 1 {
		t.Fatalf("expected exactly one changed action in diff:\n%s", shared)
	}
	if changed, err := there.Read([]byte(shared)); err != nil || changed != 1 {
		t.Fatalf("Read(diff) changed %d bindings, err = %v", changed, err)
	}
	if got := there.Keys(a.ID); !slices.Equal(got, here.Keys(a.ID)) {
		t.Fatalf("imported keys = %v, want %v", got, here.Keys(a.ID))
	}
}

func TestKeysSwappedBetweenTwoActionsAreTaken(t *testing.T) {
	m := Default()
	a, b := pair(t, m)
	keysA, keysB := m.Keys(a.ID), m.Keys(b.ID)
	file := fmt.Sprintf("%q: [%q]\n%q: [%q]\n", a.ID, keysB[0], b.ID, keysA[0])
	if changed, err := m.Read([]byte(file)); err != nil || changed != 2 {
		t.Fatalf("swap changed %d bindings, err = %v", changed, err)
	}
	if m.Keys(a.ID)[0] != keysB[0] || m.Keys(b.ID)[0] != keysA[0] {
		t.Fatalf("swapped keys = %v and %v", m.Keys(a.ID), m.Keys(b.ID))
	}
}

func TestAWrongKeymapChangesNothing(t *testing.T) {
	m := Default()
	a, b := pair(t, m)
	keysA, keysB := m.Keys(a.ID), m.Keys(b.ID)
	for name, file := range map[string]string{
		"unknown action": `"no.such.action": ["f5"]` + "\n" + `"` + a.ID + `": ["ctrl+alt+f11"]`,
		"duplicate key":  `"` + a.ID + `": ["ctrl+alt+f11"]` + "\n" + `"` + b.ID + `": ["ctrl+alt+f11"]`,
		"invalid format": "- one\n- two\n",
		"invalid key":    `"` + a.ID + `": ["ctrl+"]`,
	} {
		if changed, err := m.Read([]byte(file)); err == nil || changed != 0 {
			t.Errorf("%s: changed = %d, err = %v, want error", name, changed, err)
		}
		if !slices.Equal(m.Keys(a.ID), keysA) || !slices.Equal(m.Keys(b.ID), keysB) {
			t.Errorf("%s: mutated keys to %v and %v", name, m.Keys(a.ID), m.Keys(b.ID))
		}
	}
}
