package auxiliary

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the helper models the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreAuxiliaryCall, By: "the helper models", When: "before each helper model request is sent"},
	{Point: hooks.PostAuxiliaryCall, By: "the helper models", When: "after each helper model request succeeds or fails"},
}
