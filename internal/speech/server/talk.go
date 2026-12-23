package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Direct resolves the routes a client may call itself with the profile's credentials; services that only run here relay. Whether the
// caller runs on this computer is decided here from its connection, never from anything the caller says. Nothing in the reply is logged.
func (s *service) Direct(ctx context.Context, request *speechv1.DirectRequest) (*speechv1.DirectReply, error) {
	job, err := s.job(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	directions := job.Directions(ctx, speech.Caller{Relay: request.GetRelay(), Here: here(ctx)})
	profile := job.Config.Profile()
	return &speechv1.DirectReply{Recognition: route(profile, directions.Recognition), Speaking: route(profile, directions.Speaking)}, nil
}

// here reports whether the caller is a local process running under this user account (server.Local). Clients authenticating
// with the server password or proxied through a web front end may be remote.
func here(ctx context.Context) bool {
	return server.Local(ctx)
}

// route converts a client route, removing credentials from its relay reason.
func route(profile string, r speech.Route) *speechv1.Route {
	out := &speechv1.Route{Direct: r.Direct, Reason: clean(profile, r.Reason), Wire: r.Wire, Provider: r.Provider, BaseUrl: r.BaseURL, ApiKey: r.Key,
		Model: r.Model, Language: r.Language, Timeout: r.Timeout.Seconds(), Voice: r.Voice, Speed: r.Speed, Extra: r.Extra, MinLen: int32(r.MinLen),
		Streaming: r.Streaming}
	if r.Filter != nil {
		out.Filter = &speechv1.Filter{Phrases: r.Filter.Phrases, Repeat: r.Filter.Repeat}
	}
	return out
}

// Talk reports the voice chat mode and whether a live voice session can open. It never returns a credential.
func (s *service) Talk(ctx context.Context, request *speechv1.TalkRequest) (*speechv1.TalkReply, error) {
	job, err := s.reading(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	talk := job.Talking(ctx)
	reply := &speechv1.TalkReply{Mode: talk.Mode, Available: talk.Hindrance == nil, Service: talk.Name, Title: talk.Talker.Title, Model: talk.Model(job),
		Voice: talk.Voice(job), Hindrance: hindrance(job.Config.Profile(), talk.Hindrance)}
	if talk.Hindrance != nil {
		reply.Reason = clean(job.Config.Profile(), cmp.Or(talk.Standing.Missing, talk.Hindrance.Sentence()))
	}
	return reply, nil
}

// Converse exchanges the client's WebRTC offer for a live voice session answer; the service credential stays here and only the session ID
// and answer reach the client.
func (s *service) Converse(ctx context.Context, request *speechv1.ConverseRequest) (*speechv1.ConverseReply, error) {
	// The service parses the offer byte-exact, trailing line break included, so only emptiness is checked.
	sdp := request.GetSdp()
	if strings.TrimSpace(sdp) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A WebRTC offer is required to open a live voice session.")
	}
	job, err := s.job(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	history := make([]speech.Said, 0, len(request.GetHistory()))
	for _, said := range request.GetHistory() {
		history = append(history, speech.Said{Role: said.GetRole(), Text: said.GetText()})
	}
	return s.conversed.Once(ctx, job.Config.Profile(), request.GetRequestId(), func() (*speechv1.ConverseReply, error) {
		// A session once asked of the live voice service opens to its end, so a request sent again after a lost connection gets its answer.
		answer, talk, err := job.Converse(context.WithoutCancel(ctx), sdp, history)
		if err != nil {
			code := connect.CodeUnavailable
			if speech.IsConfig(err) {
				code = connect.CodeFailedPrecondition
			}
			return nil, connect.NewError(code, clean(job.Config.Profile(), "The live voice session could not open: "+err.Error()))
		}
		return &speechv1.ConverseReply{Session: answer.Session, Sdp: answer.SDP, Service: talk.Name, Model: answer.Model}, nil
	})
}
