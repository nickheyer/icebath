package provider

import "context"

// ReplayCost is implemented by clients that replay prior reasoning (such as signed thinking or encrypted reasoning items) billed at
// the original reply's reasoning token count. Replayed returns reasoning tokens per message aligned with request.Messages, or nil if none.
type ReplayCost interface {
	Replayed(ctx context.Context, request *Request) []int
}
