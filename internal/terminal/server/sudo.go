package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// The sudo passwords the work of the profile the request names asks of whoever sits at a window of it, the window's profile for a request
// that names none, until the window goes away: the asks that wait already, each the window shows that waits no more as settled, then each
// as it comes and each settled
func (s *service) Asks(ctx context.Context, request *terminalv1.SudoAsksRequest, out terminalv1connect.SudoServiceAsksServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	events, stop := s.terminal.SudoAsks(cfg.Profile(), request.GetShown())
	defer stop()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	// Send only the requests for work without a session, for sessions that are not open in any window, or for sessions open in this window
	window := server.WindowID(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-events:
			if !open {
				return nil
			}
			if event.Settled == "" && !s.terminal.SudoFor(window, event.Ask) {
				continue
			}
			if err := out.Send(sudoEvent(event)); err != nil {
				return err
			}
		}
	}
}

// The event as a window hears it
func sudoEvent(event terminal.SudoEvent) *terminalv1.SudoAsksResponse {
	if event.Settled != "" {
		return &terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Settled{Settled: event.Settled}}
	}
	ask := event.Ask
	return &terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Ask{Ask: &terminalv1.SudoAsk{Id: ask.ID, Profile: ask.Profile,
		Session: ask.Session, Command: ask.Command, At: ask.At.UnixMilli(), Again: ask.Again}}}
}

// Answers an ask of the work of the profile the request names, the window's for a request that names none, with the password a person
// typed at a window, an empty one declining it
func (s *service) Answer(ctx context.Context, request *terminalv1.AnswerSudoRequest) (*terminalv1.AnswerSudoResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &terminalv1.AnswerSudoResponse{Gone: !s.terminal.AnswerSudo(cfg.Profile(), request.GetId(), request.GetPassword())}, nil
}
