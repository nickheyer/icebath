package keys

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// pair returns two actions in the same context that have keys and no Refuse rule, for tests that move keys between them
func pair(t *testing.T, m *Map) (Action, Action) {
	for i, a := range m.Actions() {
		for _, b := range m.Actions()[i+1:] {
			if a.Context == b.Context && a.Refuse == nil && b.Refuse == nil && len(m.Keys(a.ID)) > 0 && len(m.Keys(b.ID)) > 0 {
				return a, b
			}
		}
	}
	t.Fatal("no two actions in one context have keys")
	return Action{}, Action{}
}

func TestAKeymapReadBackChangesNothing(t *testing.T) {
	m := Default()
	if changed, err := m.Read(m.File(false)); err != nil || changed != 0 {
		t.Fatalf("reading the keymap back changed %d and said %v", changed, err)
	}
	if !strings.HasPrefix(string(m.File(false)), "# icebath key bindings") {
		t.Fatal("the file does not say what it is")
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
		t.Fatalf("the shared keymap lists more or less than the one changed action:\n%s", shared)
	}
	if changed, err := there.Read([]byte(shared)); err != nil || changed != 1 {
		t.Fatalf("reading the shared keymap changed %d and said %v", changed, err)
	}
	if got := there.Keys(a.ID); !slices.Equal(got, here.Keys(a.ID)) {
		t.Fatalf("the action has %v there, %v here", got, here.Keys(a.ID))
	}
}

func TestKeysSwappedBetweenTwoActionsAreTaken(t *testing.T) {
	m := Default()
	a, b := pair(t, m)
	keysA, keysB := m.Keys(a.ID), m.Keys(b.ID)
	file := fmt.Sprintf("%q: [%q]\n%q: [%q]\n", a.ID, keysB[0], b.ID, keysA[0])
	if changed, err := m.Read([]byte(file)); err != nil || changed != 2 {
		t.Fatalf("the swap changed %d and said %v", changed, err)
	}
	if m.Keys(a.ID)[0] != keysB[0] || m.Keys(b.ID)[0] != keysA[0] {
		t.Fatalf("after the swap %v and %v", m.Keys(a.ID), m.Keys(b.ID))
	}
}

func TestAWrongKeymapChangesNothing(t *testing.T) {
	m := Default()
	a, b := pair(t, m)
	keysA, keysB := m.Keys(a.ID), m.Keys(b.ID)
	for name, file := range map[string]string{
		"no such action":     `"no.such.action": ["f5"]` + "\n" + `"` + a.ID + `": ["ctrl+alt+f11"]`,
		"one key for both":   `"` + a.ID + `": ["ctrl+alt+f11"]` + "\n" + `"` + b.ID + `": ["ctrl+alt+f11"]`,
		"not a keymap":       "- one\n- two\n",
		"a key that is none": `"` + a.ID + `": ["ctrl+"]`,
	} {
		if changed, err := m.Read([]byte(file)); err == nil || changed != 0 {
			t.Errorf("%s: changed %d and said %v", name, changed, err)
		}
		if !slices.Equal(m.Keys(a.ID), keysA) || !slices.Equal(m.Keys(b.ID), keysB) {
			t.Errorf("%s: left %v and %v", name, m.Keys(a.ID), m.Keys(b.ID))
		}
	}
}
