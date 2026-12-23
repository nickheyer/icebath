package transport

import (
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// closedEarly indicates the server closed the stream before completing the response.
var closedEarly = errors.New("server closed stream before response completed")

// Closed returns an Empty error indicating the server closed the stream before completing the response.
func (r Refused) Closed() *provider.APIError {
	return r.Empty("The provider closed the stream before completing the response. Please send your message again.", closedEarly)
}

// Broken builds a Cut describing a stream failure after partial output.
func Broken(err error, tools []string) *provider.Cut {
	failure, _ := errors.AsType[*provider.APIError](err)
	return &provider.Cut{Stream: true, CleanEOF: errors.Is(err, closedEarly), Dropped: tools,
		Overflow: failure != nil && failure.Kind == provider.ErrContextOverflow}
}

// errRunaway aborts a stream that enters a repetition loop.
var errRunaway = errors.New("response entered a repetition loop")

// looping wraps a client to abort streams when output or reasoning text enters a repetition loop.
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
	log.Warn().Msgf("Runaway repetition detected in streamed %s; stream cut. model=%s provider=%s", channel, request.Model,
		l.client.Route().Provider)
	if response == nil || response.Message == nil {
		response = &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text.String(),
			Reasoning: reasoning.String()}}
	}
	response.FinishReason, response.Message.FinishReason, response.Cut = "length", "length", &provider.Cut{Runaway: true}
	return response, nil
}
