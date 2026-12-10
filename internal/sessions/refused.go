package sessions

import "context"

// RefusedKind is the display kind for a user message rejected by a provider safety filter. It renders as folded history with
// Message.Refused and is excluded from future model context.
const RefusedKind = "content_refused"

// Refusals removes safety-filtered turns from model context while preserving the user's message in display history.
type Refusals interface {
	// RetainRefused rewinds the turn starting at boundary (or the newest user turn if not an active user row), keeping any summary
	// handoff as a hidden model row and re-showing the user-sent prompt as folded history with RefusedKind and notice. Returns false if no
	// user turn exists; enforces RewindTurn ownership/lock guards and rejects blank notices with invalid_params.
	RetainRefused(ctx context.Context, id string, boundary int64, notice string) (bool, error)
}
