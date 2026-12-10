package app

import (
	"testing"

	onepasswordv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

func TestHeldAccountIsOffered(t *testing.T) {
	accounts := []*onepasswordv1.Account{{Address: "my.1password.com", Email: "me@example.com"}}
	ids := func(choices []tui.Choice) []string {
		var out []string
		for _, choice := range choices {
			out = append(out, choice.ID)
		}
		return out
	}
	// Unrecognized configured accounts are preserved verbatim as choices so selecting them leaves the setting unchanged.
	if got := ids(withHeld(accounts, " ${OP_ACCOUNT} ")); len(got) != 2 || got[0] != "my.1password.com" || got[1] != "${OP_ACCOUNT}" {
		t.Fatalf("choices = %v, want [my.1password.com ${OP_ACCOUNT}]", got)
	}
	// Known or empty account values do not add extra choices, and empty choice IDs are excluded.
	for _, held := range []string{"my.1password.com", ""} {
		if got := ids(withHeld(accounts, held)); len(got) != 1 || got[0] == "" {
			t.Fatalf("withHeld(..., %q) = %v, want single non-empty choice", held, got)
		}
	}
}
