package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Header a window names the language it speaks in, on every request of its connection
const LanguageHeader = "Icebath-Language"

// Has each request of a window speak the language this gives for the profile the window works on and the language it names
func (s *Server) Speaking(speak func(profile, named string) *lang.Language) {
	s.speak = speak
}

// Has each request of the HTTP API speak the language this gives for its profile and the languages it accepts
func (s *Server) Accepting(accept func(cfg *config.Config, accept string) *lang.Language) {
	s.accept = accept
}

// Carries in the context of each request the language it speaks: the one its window names, otherwise what the profile it works on speaks
func (s *Server) spoken(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		info, ok := connect.CallInfoForServerContext(ctx)
		if !ok || s.speak == nil {
			return next(ctx, spec, stream)
		}
		profile := strings.TrimSpace(info.RequestHeader().Get(ProfileHeader))
		named := strings.TrimSpace(info.RequestHeader().Get(LanguageHeader))
		return next(lang.With(ctx, s.speak(profile, named)), spec, stream)
	}
}

// A refusal whose message is the error's, which the request's language says where the error holds messages: what a handler returns for
// an error a user reads
func Refuse(code connect.Code, err error) *connect.Error {
	return connect.NewError(code, err.Error()).WithCause(err)
}

// The refusal with its message said in the language of the request, where its cause holds what it says. A refusal of a peer as it came
func said(ctx context.Context, refused *connect.Error) *connect.Error {
	cause := refused.Unwrap()
	if cause == nil || refused.IsRemote() {
		return refused
	}
	english := cause.Error()
	message := refused.Message()
	if !strings.Contains(message, english) {
		return refused
	}
	translated := strings.Replace(message, english, lang.Of(ctx).Error(cause), 1)
	if translated == message {
		return refused
	}
	out := connect.NewError(refused.Code(), translated).WithCause(cause)
	for _, detail := range refused.Details() {
		out = out.WithDetail(detail)
	}
	return out
}
