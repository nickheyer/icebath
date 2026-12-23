package tools

import (
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Ran records a provider-managed tool call as a step toward the next skill review.
func (n *notes) Ran(call *tools.Call) {
	n.reviews.Iterated(call.SessionID)
}
