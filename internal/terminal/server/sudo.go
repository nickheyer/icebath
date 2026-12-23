package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// Asks streams pending and incoming sudo password prompts for the requested profile (or the window's profile when omitted) until the client disconnects, also marking resolved prompts as settled.
func (s *service) Asks(ctx context.Context, request *terminalv1.SudoAsksRequest, out terminalv1connect.SudoServiceAsksServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	if !s.windows.Accepts(server.WindowID(ctx), server.RequestSudo) {
		return connect.NewError(connect.CodeFailedPrecondition, "This window did not declare support for sudo requests.")
	}
	hears := s.hears(ctx)
	events, stop := s.terminal.SudoAsks(cfg.Profile(), request.GetShown(), hears)
	defer stop()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-events:
			if !open {
				return nil
			}
			if event.Settled == "" && !hears(event.Ask) {
				continue
			}
			if err := out.Send(sudoEvent(event)); err != nil {
				return err
			}
		}
	}
}

// hears returns a filter for prompts the calling window may see and answer: sessionless prompts, prompts for sessions not open in any
// window, and prompts for sessions open or attached in this window, provided the window still handles sudo requests.
func (s *service) hears(ctx context.Context) func(terminal.SudoAsk) bool {
	window := server.WindowID(ctx)
	return func(ask terminal.SudoAsk) bool {
		if !s.windows.Accepts(window, server.RequestSudo) {
			return false
		}
		return s.terminal.SudoFor(window, ask) || server.Attached(ctx, ask.Session)
	}
}

// sudoEvent converts an internal sudo event to its protobuf representation.
func sudoEvent(event terminal.SudoEvent) *terminalv1.SudoAsksResponse {
	if event.Settled != "" {
		return &terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Settled{Settled: event.Settled}}
	}
	ask := event.Ask
	return &terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Ask{Ask: &terminalv1.SudoAsk{Id: ask.ID, Profile: ask.Profile,
		Session: ask.Session, Command: ask.Command, At: ask.At.UnixMilli(), Again: ask.Again}}}
}

// Answer submits a user-entered password (or an empty string to decline) for a pending sudo prompt.
func (s *service) Answer(ctx context.Context, request *terminalv1.AnswerSudoRequest) (*terminalv1.AnswerSudoResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.answered.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*terminalv1.AnswerSudoResponse, error) {
		// A window answers the prompts it is shown and no other, so the rule its stream is filtered by applies here too.
		answered := s.terminal.AnswerSudo(cfg.Profile(), request.GetId(), request.GetPassword(), s.hears(ctx))
		return &terminalv1.AnswerSudoResponse{Gone: !answered}, nil
	})
}

// Offers declares the sudo request capability for windows that stream Asks.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestSudo}}
}
