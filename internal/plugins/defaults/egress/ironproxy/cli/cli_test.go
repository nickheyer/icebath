package cli

import (
	"testing"

	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
)

// Where the keys come from is said in words, and as the settings write it where they name a variable
func TestSourceIsSaid(t *testing.T) {
	for value, want := range map[string]string{ironconfig.FromBitwarden: "Bitwarden", ironconfig.FromEnv: "Environment", "": "Environment",
		"${ICEBATH_TEST_SOURCE}": "${ICEBATH_TEST_SOURCE}"} {
		if got := source(value); got != want {
			t.Errorf("%q is said as %q", value, got)
		}
	}
}
