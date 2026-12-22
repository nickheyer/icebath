package strs

import "testing"

// TestToggle verifies switch word parsing, toggling, case and whitespace handling, and that an unknown word keeps the state.
func TestToggle(t *testing.T) {
	cases := []struct {
		word string
		now  bool
		want bool
		ok   bool
	}{
		{"", false, true, true},
		{"", true, false, true},
		{"toggle", true, false, true},
		{"  TOGGLE  ", false, true, true},
		{"on", false, true, true},
		{"yes", false, true, true},
		{"true", false, true, true},
		{"show", false, true, true},
		{"off", true, false, true},
		{"no", true, false, true},
		{"false", true, false, true},
		{"hide", true, false, true},
		{" ON ", false, true, true},
		{"status", true, true, false},
		{"maybe", false, false, false},
	}
	for _, tc := range cases {
		got, ok := Toggle(tc.word, tc.now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Toggle(%q, %v) = (%v, %v), want (%v, %v)", tc.word, tc.now, got, ok, tc.want, tc.ok)
		}
	}
}
