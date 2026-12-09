package sessions

import "context"

// RefusedKind is the display kind of a user message whose turn a provider's safety filter refused. The message is shown as folded history
// with the notice Message.Refused carries, and no model is sent it again.
const RefusedKind = "content_refused"

// Refusals takes a turn that a provider's safety filter refused out of what the model reads, while the user keeps seeing the message that
// started it. A safety filter judges the whole conversation, so a refused turn left in it is refused again with every later message and the
// session stays locked.
type Refusals interface {
	// RetainRefused rewinds the refused turn of the session in one write. The turn starts at boundary when that is an active user row of
	// the session, else at the newest user turn the model reads. The row that starts it and every later active row leave what the model
	// reads, the way RewindTurn takes them back, and the handoff of a summary carrier stays as a new hidden row the model reads. In the
	// same write, the row the user was shown of a start the user sent shows again as folded history with the display kind RefusedKind and
	// the notice under content_refused in its display metadata, which Message.Refused reads back; a start icebath wrote, such as a hidden
	// prompt, stays out of sight. The notices shown after the turn stay after the message, the rewind count moves and the counts are
	// taken again. It returns false with nothing written when the session holds no user turn, as a session the store does not have holds
	// none. The guards of RewindTurn apply: a session a summary ended, a live summary lock or turn lease, and a session this process does
	// not run each refuse, and so does a change of the active rows between the read and the write (*fault.RewindRefused). A blank notice
	// refuses with invalid_params.
	RetainRefused(ctx context.Context, id string, boundary int64, notice string) (bool, error)
}
