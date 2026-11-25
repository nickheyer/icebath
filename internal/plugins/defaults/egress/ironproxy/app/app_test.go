package app

import "testing"

// The row of the switch says On or Off, and a switch written as ${NAME} as it is written, never as what its variable holds
func TestTheSwitchIsShownAsWritten(t *testing.T) {
	for value, want := range map[string]string{`"${HIDE_KEYS}"`: "${HIDE_KEYS}", "true": "On", "false": "Off"} {
		if got := switchShown(value); got != want {
			t.Errorf("the switch %s is shown as %q", value, got)
		}
	}
}
