package app

import (
	"testing"

	onepasswordv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

func TestHeldAccountIsOffered(t *testing.T) {
	first := []tui.Choice{{ID: "", Title: "The account op uses by default"}}
	accounts := []*onepasswordv1.Account{{Address: "my.1password.com", Email: "me@example.com"}}
	ids := func(choices []tui.Choice) []string {
		var out []string
		for _, choice := range choices {
			out = append(out, choice.ID)
		}
		return out
	}
	// The account in use as the settings write it is offered when it is none of the accounts op knows, so picking it keeps it so
	if got := ids(withHeld(first, accounts, " ${OP_ACCOUNT} ")); len(got) != 3 || got[1] != "my.1password.com" || got[2] != "${OP_ACCOUNT}" {
		t.Fatalf("the choices are %v", got)
	}
	// One op knows, and none at all, add nothing
	for _, held := range []string{"my.1password.com", ""} {
		if got := ids(withHeld(first, accounts, held)); len(got) != 2 {
			t.Fatalf("with %q held the choices are %v", held, got)
		}
	}
}
