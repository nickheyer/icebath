package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a request of the slower tier is waited on, the client timeout the vendors' flex guides give (OpenAI's and Microsoft's 15
// minutes, Google's "10 minutes or more" with examples of 900000 ms), and the longest wait a refusal of it for want of room is followed
// for before the request goes at the usual tier
const (
	FlexBound = 15 * time.Minute
	FlexWait  = time.Minute
)

// The timeouts of a request that asked for the slower tier, whose answers come later than the usual tier's: its silence bounds raised to
// FlexBound, unless the provider's own setting gave the request a closer bound
func (t Timeouts) Flex() Timeouts {
	if t.Configured {
		return t
	}
	raise := func(d time.Duration) time.Duration {
		if d > 0 && d < FlexBound {
			return FlexBound
		}
		return d
	}
	t.Request, t.Stale, t.Read, t.Lifetime = raise(t.Request), raise(t.Stale), raise(t.Read), raise(t.Lifetime)
	return t
}

// What becomes of a request that asked for the slower tier on a platform that never falls back from it by itself (Google's Gemini API,
// Microsoft Foundry, Amazon Bedrock): it waits out a short wait its refusal asks, once, then goes at the usual tier, which its answer says
type Slower struct {
	waited, usual bool
}

// The request to send again after one asking for the slower tier failed, nil where the failure is none of the tier's: no room for it now
// (429, 503, 529), what the refusal asks waited out once within FlexWait and the request sent again as it was, otherwise at the usual tier;
// the tier not served for the model (400 naming it), at the usual tier at once, which known records so the next requests for the model
// go at the usual tier. The status lines say so, naming the platform and the model. An error only where the context ended while it waited
func (s *Slower) Again(ctx context.Context, err error, request *provider.Request, platform string, known *Model,
	fn provider.StreamFunc) (*provider.Request, error) {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || s.usual || known.Facts.AskedTier(request.Extra) != "flex" {
		return nil, nil
	}
	model := cmp.Or(known.Route().Model, "unknown-model")
	text := strings.ToLower(failure.Code + " " + failure.Type + " " + failure.Message)
	switch failure.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, 529:
		if wait := failure.RetryAfter; !s.waited && wait > 0 && wait <= FlexWait {
			s.waited = true
			Say(fn, provider.EventWait, fmt.Sprintf("The flex tier of %s has no room for %s now, so the request waits %s for it.", platform, model,
				strs.Span(wait)))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			Say(fn, provider.EventWait, "")
			return request, nil
		}
		Say(fn, provider.EventStatus, fmt.Sprintf("The flex tier of %s has no room for %s now, so this request goes at the usual tier and "+
			"costs what it does.", platform, model))
	case http.StatusBadRequest:
		if !strings.Contains(text, "tier") && !strings.Contains(text, "flex") {
			return nil, nil
		}
		Say(fn, provider.EventStatus, fmt.Sprintf("%s does not serve %s at the flex tier, so this request goes at the usual tier and costs "+
			"what it does.", platform, model))
		known.Refuse(provider.TierRefusal("flex"), provider.RemedyDrop)
	default:
		return nil, nil
	}
	s.usual = true
	usual := *request
	usual.Extra = known.Facts.WithoutTier(request.Extra)
	return &usual, nil
}

// Whether the request went again at the usual tier, which its answer says in Refused so the caller stops asking for the slower one a while
func (s *Slower) Refused() bool {
	return s.usual
}
