package credentials

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists credential lifecycle hook points shown in hooks UI and Doctor.
var Fires = []hooks.Site{
	{Point: hooks.AccountExhausted, By: "provider accounts", When: "when an account reaches a limit or its sign-in is refused"},
}
