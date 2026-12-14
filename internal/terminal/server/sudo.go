package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// Asks streams pending and incoming sudo password prompts for the requested profile (or the window's profile when omitted) until the client disconnects, also marking resolved prompts as settled.
func (s *service) Asks(ctx context.Context, request *terminalv1.SudoAsksRequest, out terminalv1connect.SudoServiceAsksServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	// Send only prompts without a session, for sessions not open in any window, or for sessions open or attached in this window.
	window := server.WindowID(ctx)
	hears := func(ask terminal.SudoAsk) bool {
		return s.terminal.SudoFor(window, ask) || server.Attached(ctx, ask.Session)
	}
	events, stop := s.terminal.SudoAsksFor(cfg.Profile(), request.GetShown(), hears)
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
	return &terminalv1.AnswerSudoResponse{Gone: !s.terminal.AnswerSudo(cfg.Profile(), request.GetId(), request.GetPassword())}, nil
}

// Offers names the prompt the terminal adds to capability negotiation: a sudo password asked of the windows that stream Asks.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{"sudo"}}
}
