package transport

import (
	"cmp"
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Client whose reply text has the reasoning blocks a model writes into it taken out, as it streams and as it is kept, through one Scrubber
// a response. What a block hides streams on as reasoning while the wire streams no reasoning of its own
type scrubbed struct {
	client provider.Client
}

func (s *scrubbed) Route() provider.Route {
	return s.client.Route()
}

func (s *scrubbed) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	scrub := NewScrubber()
	// The wire streamed reasoning of its own, visible text went on, and the consumer refused an event
	native, shown, refused := false, false, false
	send := func(event provider.StreamEvent) error {
		if err := fn(event); err != nil {
			refused = true
			return err
		}
		return nil
	}
	var watch provider.StreamFunc
	if fn != nil {
		watch = func(event provider.StreamEvent) error {
			switch event.Kind {
			case provider.EventReasoningDelta:
				native = true
			case provider.EventTextDelta:
				visible := scrub.Feed(event.Text)
				if hidden := scrub.Hidden(); hidden != "" && !native {
					if err := send(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: hidden}); err != nil {
						return err
					}
				}
				if !shown {
					visible = strings.TrimLeft(visible, "\n")
				}
				if visible == "" {
					return nil
				}
				shown = true
				return send(provider.StreamEvent{Kind: provider.EventTextDelta, Text: visible})
			}
			return send(event)
		}
	}
	response, err := s.client.Stream(ctx, request, watch)
	// Prose held back as the start of a tag goes on once the reply ended, and once a stream broke after visible text went on, so a stream
	// that broke before is asked again
	if tail := scrub.Flush(); tail != "" && fn != nil && !refused && ctx.Err() == nil && (err == nil || shown) {
		if sent := send(provider.StreamEvent{Kind: provider.EventTextDelta, Text: tail}); sent != nil && err == nil {
			err = sent
		}
	}
	if response != nil && response.Message != nil {
		message := response.Message
		raw := message.GetText()
		if !strings.ContainsRune(raw, '<') {
			message.Text = strings.TrimLeft(raw, "\n")
			return response, err
		}
		visible := scrub.Feed(raw)
		hidden := scrub.Hidden()
		message.Text = strings.TrimLeft(visible+scrub.Flush(), "\n")
		if message.GetReasoning() == "" {
			message.Reasoning = cmp.Or(InlineReasoning(raw), strings.TrimSpace(hidden))
		}
	}
	return response, err
}

func (s *scrubbed) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, s.client, request)
}

func (s *scrubbed) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, s.client, request)
}
