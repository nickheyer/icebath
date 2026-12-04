package credentials

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the accounts of providers the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.AccountExhausted, By: "provider accounts", When: "when an account reaches a limit or its sign-in is refused"},
}
