package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// LanguageHeader specifies the client's preferred UI language on each request.
const LanguageHeader = "Icebath-Language"

// Speaking registers the resolver that selects a language for a window's profile and requested language.
func (s *Server) Speaking(speak func(profile, named string) *lang.Language) {
	s.speak = speak
}

// Accepting registers the resolver that selects a language for an HTTP API request from Accept-Language.
func (s *Server) Accepting(accept func(cfg *config.Config, accept string) *lang.Language) {
	s.accept = accept
}

// spoken attaches the resolved language for the request's profile and window header to the context.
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

// Refuse wraps err in a Connect error with code and preserves err as its cause for request-locale translation.
func Refuse(code connect.Code, err error) *connect.Error {
	return connect.NewError(code, err.Error()).WithCause(err)
}

// said translates a local Connect error's cause message into the request language.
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
