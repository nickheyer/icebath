package app

import "testing"

// TestTheSwitchIsShownAsWritten verifies On/Off formatting and verbatim ${NAME} variable preservation.
func TestTheSwitchIsShownAsWritten(t *testing.T) {
	for value, want := range map[string]string{`"${HIDE_KEYS}"`: "${HIDE_KEYS}", "true": "On", "false": "Off"} {
		if got := switchShown(value); got != want {
			t.Errorf("switchShown(%s) = %q, want %q", value, got, want)
		}
	}
}
