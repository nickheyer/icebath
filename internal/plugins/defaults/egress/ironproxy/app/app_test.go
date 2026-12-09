package app

import "testing"

// The switch row shows On or Off, and shows a switch written as ${NAME} unchanged, never the value of that variable
func TestTheSwitchIsShownAsWritten(t *testing.T) {
	for value, want := range map[string]string{`"${HIDE_KEYS}"`: "${HIDE_KEYS}", "true": "On", "false": "Off"} {
		if got := switchShown(value); got != want {
			t.Errorf("the switch %s is shown as %q", value, got)
		}
	}
}
