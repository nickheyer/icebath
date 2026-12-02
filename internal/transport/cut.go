package transport

import (
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Cause of the error of a stream the server closed without an error before the provider said the reply ended
var closedEarly = errors.New("the server closed the stream before the reply ended")

// Error of a stream that came to its end without an error before the provider said the reply ended, and with no whole tool call to stand
// on, or with one still being written: asked again while nothing of the reply came, the reply cut where it stopped once something did
func (r Refused) Closed() *provider.APIError {
	return r.Empty("The provider closed the stream before the reply ended. Send your message again.", closedEarly)
}

// Cut of a stream that failed after part of the reply came: it broke, or the server closed it early, the calls of the tools it began
// dropped, and an overflow when that is what broke it
func Broken(err error, tools []string) *provider.Cut {
	failure, _ := errors.AsType[*provider.APIError](err)
	return &provider.Cut{Stream: true, CleanEOF: errors.Is(err, closedEarly), Dropped: tools,
		Overflow: failure != nil && failure.Kind == provider.ErrContextOverflow}
}

// What the consumer of a stream returns to stop a reply that turned into a runaway loop, which the wire gives back as it ends
var errRunaway = errors.New("the reply turned into a runaway loop of repeated text")

// Client whose replies and reasoning are watched for a runaway loop of repeated text as they stream, the stream stopped once one comes and
// the reply cut there
type looping struct {
	client provider.Client
}

func (l *looping) Route() provider.Route {
	return l.client.Route()
}

func (l *looping) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	var replyWatch, reasoningWatch RunawayWatch
	var text, reasoning strings.Builder
	channel := ""
	response, err := l.client.Stream(ctx, request, func(event provider.StreamEvent) error {
		if channel != "" {
			return errRunaway
		}
		switch event.Kind {
		case provider.EventTextDelta:
			text.WriteString(event.Text)
			if replyWatch.Feed(event.Text) {
				channel = "content"
			}
		case provider.EventReasoningDelta:
			reasoning.WriteString(event.Text)
			if reasoningWatch.Feed(event.Text) {
				channel = "reasoning"
			}
		}
		if fn != nil {
			if err := fn(event); err != nil {
				return err
			}
		}
		if channel != "" {
			return errRunaway
		}
		return nil
	})
	if channel == "" || ctx.Err() != nil || err != nil && !errors.Is(err, errRunaway) {
		return response, err
	}
	log.Warn().Msgf("Runaway repetition detected in the streamed %s, so the stream was cut. model=%s provider=%s", channel, request.Model,
		l.client.Route().Provider)
	if response == nil || response.Message == nil {
		response = &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text.String(),
			Reasoning: reasoning.String()}}
	}
	response.FinishReason, response.Message.FinishReason, response.Cut = "length", "length", &provider.Cut{Runaway: true}
	return response, nil
}
