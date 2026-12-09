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
	// The held account is offered verbatim when op does not know it, so picking it keeps the setting unchanged
	if got := ids(withHeld(accounts, " ${OP_ACCOUNT} ")); len(got) != 2 || got[0] != "my.1password.com" || got[1] != "${OP_ACCOUNT}" {
		t.Fatalf("the choices are %v", got)
	}
	// One op knows, and none at all, add nothing, and no choice stands for an unset account
	for _, held := range []string{"my.1password.com", ""} {
		if got := ids(withHeld(accounts, held)); len(got) != 1 || got[0] == "" {
			t.Fatalf("with %q held the choices are %v", held, got)
		}
	}
}
