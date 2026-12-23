package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// FlexBound is the default timeout floor for flex-tier requests (matching vendor 15-minute guidelines).
// FlexWait is the maximum retry delay before falling back from flex to the standard tier.
const (
	FlexBound = 15 * time.Minute
	FlexWait  = time.Minute
)

// Flex raises unconfigured silence timeouts to FlexBound for flex-tier requests.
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

// Slower manages retry-once-then-fallback state for flex-tier requests on platforms without automatic fallback.
type Slower struct {
	waited, usual bool
}

// Again returns a retry request after a flex-tier failure (waiting once on short 429/503/529 delays,
// then stripping the flex tier and recording unsupported models), or nil if the error is unrelated.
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
			Say(fn, provider.EventWait, fmt.Sprintf("The %s flex tier is busy for %s; waiting %s.", platform, model,
				strs.Span(wait)))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			Say(fn, provider.EventWait, "")
			return request, nil
		}
		Say(fn, provider.EventStatus, fmt.Sprintf("The %s flex tier is busy for %s; falling back to the standard tier "+
			"(standard pricing applies).", platform, model))
	case http.StatusBadRequest:
		if !strings.Contains(text, "tier") && !strings.Contains(text, "flex") {
			return nil, nil
		}
		Say(fn, provider.EventStatus, fmt.Sprintf("%s does not support the flex tier for %s; using the standard tier "+
			"(standard pricing applies).", platform, model))
		known.Refuse(provider.TierRefusal("flex"), provider.RemedyDrop)
	default:
		return nil, nil
	}
	s.usual = true
	usual := *request
	usual.Extra = known.Facts.WithoutTier(request.Extra)
	return &usual, nil
}

// Refused reports whether the request fell back from flex to the standard tier.
func (s *Slower) Refused() bool {
	return s.usual
}
