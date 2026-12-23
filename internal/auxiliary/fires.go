package auxiliary

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted around helper model requests.
var Fires = []hooks.Site{
	{Point: hooks.PreAuxiliaryCall, By: "the helper models", When: "before each helper model request is sent"},
	{Point: hooks.PostAuxiliaryCall, By: "the helper models", When: "after each helper model request succeeds or fails"},
}
