package cli

import (
	"testing"

	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
)

// TestSourceIsSaid verifies credential source formatting and verbatim variable preservation.
func TestSourceIsSaid(t *testing.T) {
	for value, want := range map[string]string{ironconfig.FromBitwarden: "Bitwarden", ironconfig.FromEnv: "Environment", "": "Environment",
		"${ICEBATH_TEST_SOURCE}": "${ICEBATH_TEST_SOURCE}"} {
		if got := source(value); got != want {
			t.Errorf("source(%q) = %q, want %q", value, got, want)
		}
	}
}
