package provider

import "context"

// ReplayCost is a client whose wire replays reasoning of earlier replies, such as signed thinking or encrypted reasoning items, which the
// provider bills as input at the reasoning count of the reply that made it, whatever its sent bytes are. Replayed returns the tokens of
// reasoning each message of the request replays as the wire would send it, aligned with request.Messages, 0 for a message that replays
// none. nil when the wire replays no reasoning of the request.
type ReplayCost interface {
	Replayed(ctx context.Context, request *Request) []int
}
