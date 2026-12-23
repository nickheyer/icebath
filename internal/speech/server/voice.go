package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// voiceService serves voice mode: conversations of clients and voice mode on this computer's own microphone and speakers.
type voiceService struct {
	srv    *server.Server
	config *config.Config
	voice  *voice.Voice
	// Answers of the requests that carried a request ID
	stoppedByPhrase server.Receipts[*speechv1.StopPhraseReply]
	startedHere     server.Receipts[*speechv1.HereState]
	stoppedHere     server.Receipts[*speechv1.HereState]
}

// RegisterVoice registers VoiceService, which runs voice mode for clients and on this computer's own microphone and speakers.
func RegisterVoice(srv *server.Server, cfg *config.Config, vo *voice.Voice) {
	srv.Register(&voiceService{srv: srv, config: cfg, voice: vo})
}

func (s *voiceService) Mount(services *connect.Server) {
	speechv1connect.RegisterVoiceServiceHandler(services, s)
}

// Guards requires user confirmation from unproven local callers before voice mode on this computer starts or stops, since it opens
// this computer's microphone.
func (s *voiceService) Guards() map[string]string {
	return map[string]string{
		speechv1connect.VoiceServiceStartHereProcedure: server.CanLower,
		speechv1connect.VoiceServiceStopHereProcedure:  server.CanLower,
	}
}

// Close ends every conversation and voice mode here.
func (s *voiceService) Close() error {
	return s.voice.Close()
}

// profile resolves the profile a request names and refuses one the caller's ticket does not reach.
func (s *voiceService) profile(ctx context.Context, name string) (*config.Config, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	// The transport checks a profile-scoped ticket against a request's top-level profile only, and a conversation's profile sits in
	// its start message or in the conversation, so it is checked here.
	if grant, ok := server.Granted(ctx); ok && !grant.Reaches(cfg.Profile()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+grant.Profile+", not "+
			cfg.Profile()+".")
	}
	return cfg, nil
}

// refusal turns why a conversation cannot start into a Connect error.
func refusal(err error) error {
	if refused, ok := errors.AsType[*voice.Refusal](err); ok {
		code := connect.CodeFailedPrecondition
		if refused.Invalid {
			code = connect.CodeInvalidArgument
		}
		return connect.NewError(code, refused.Text)
	}
	return err
}

// open starts the conversation start asks for, or takes back the one it resumes.
func (s *voiceService) open(ctx context.Context, start *speechv1.VoiceStart) (*voice.Conversation, *voice.Stream, error) {
	if start == nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, "The first message of a voice conversation must start it.")
	}
	name := start.GetProfile()
	if resume := start.GetResume(); resume != "" && name == "" {
		if c, ok := s.voice.Conversations().Get(resume); ok {
			name = c.Profile()
		}
	}
	cfg, err := s.profile(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	surface := s.srv.Caller(ctx, start.GetSurface()).Stamp()
	c, events, err := s.voice.Open(ctx, cfg, start, surface, server.Local(ctx))
	if err != nil {
		return nil, nil, refusal(err)
	}
	return c, events, nil
}

// send passes the events of a stream to the client until the stream ends, ctx ends, or a send fails.
func send(ctx context.Context, events *voice.Stream, to func(*speechv1.DuplexEvent) error) error {
	for {
		e, ok := events.Next(ctx)
		if !ok {
			return nil
		}
		if err := to(e); err != nil {
			return err
		}
	}
}

// Duplex runs one conversation over a two-way stream: the first request starts it, later requests feed it, and its events flow back.
// When the stream closes the conversation waits for its client to take it back.
func (s *voiceService) Duplex(ctx context.Context, stream speechv1connect.VoiceServiceDuplexServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	c, events, err := s.open(ctx, first.GetStart())
	if err != nil {
		return err
	}
	go func() {
		for {
			request, err := stream.Receive()
			if err != nil {
				return
			}
			c.Take(request)
		}
	}()
	err = send(ctx, events, stream.Send)
	c.Leave(events)
	return err
}

// Open opens a conversation whose client sends its half with Push.
func (s *voiceService) Open(ctx context.Context, start *speechv1.VoiceStart, stream speechv1connect.VoiceServiceOpenServerStream) error {
	c, events, err := s.open(ctx, start)
	if err != nil {
		return err
	}
	err = send(ctx, events, stream.Send)
	c.Leave(events)
	return err
}

// conversation returns the open conversation id when the caller reaches its profile.
func (s *voiceService) conversation(ctx context.Context, id string) (*voice.Conversation, bool) {
	c, ok := s.voice.Conversations().Get(id)
	if !ok {
		return nil, false
	}
	if _, err := s.profile(ctx, c.Profile()); err != nil {
		return nil, false
	}
	return c, true
}

// Push sends one part into an open conversation, in the order of its sequence.
func (s *voiceService) Push(ctx context.Context, request *speechv1.PushRequest) (*speechv1.PushReply, error) {
	c, ok := s.conversation(ctx, request.GetConversation())
	if !ok {
		return &speechv1.PushReply{Refusal: speechv1.PushRefusal_PUSH_REFUSAL_UNKNOWN}, nil
	}
	refused := c.Push(ctx, request.GetSequence(), request.GetRequest())
	return &speechv1.PushReply{Ok: refused == speechv1.PushRefusal_PUSH_REFUSAL_UNSPECIFIED, Refusal: refused}, nil
}

// Conversations lists the open conversations of the profiles the caller reaches, or of the profile it names.
func (s *voiceService) Conversations(ctx context.Context, request *speechv1.ConversationsRequest) (*speechv1.ConversationsReply, error) {
	only := ""
	if request.GetProfile() != "" {
		cfg, err := s.profile(ctx, request.GetProfile())
		if err != nil {
			return nil, err
		}
		only = cfg.Profile()
	}
	reply := &speechv1.ConversationsReply{}
	for _, c := range s.voice.Conversations().List() {
		profile := c.Profile()
		if only != "" && profile != only {
			continue
		}
		if _, err := s.profile(ctx, profile); err != nil {
			continue
		}
		reply.Conversations = append(reply.Conversations, c.Listed())
	}
	return reply, nil
}

// Watch streams the events of an open conversation to a client that watches it.
func (s *voiceService) Watch(ctx context.Context, request *speechv1.WatchRequest, stream speechv1connect.VoiceServiceWatchServerStream) error {
	c, ok := s.conversation(ctx, request.GetConversation())
	if !ok {
		return connect.NewError(connect.CodeNotFound, "No open voice conversation has that ID.")
	}
	events, leave := c.Watch()
	defer leave()
	return send(ctx, events, stream.Send)
}

// StopPhrase tells whether typed text is a stop phrase, and stops the named conversation when it is.
func (s *voiceService) StopPhrase(ctx context.Context, request *speechv1.StopPhraseRequest) (*speechv1.StopPhraseReply, error) {
	scope := request.GetConversation() + "\x00" + request.GetProfile()
	return s.stoppedByPhrase.Once(ctx, scope, request.GetRequestId(), func() (*speechv1.StopPhraseReply, error) {
		if id := request.GetConversation(); id != "" {
			c, ok := s.conversation(ctx, id)
			if !ok {
				return nil, connect.NewError(connect.CodeNotFound, "No open voice conversation has that ID.")
			}
			stop, stopped := c.StopPhrase(request.GetText())
			return &speechv1.StopPhraseReply{Stop: stop, Stopped: stopped}, nil
		}
		cfg, err := s.profile(ctx, request.GetProfile())
		if err != nil {
			return nil, err
		}
		return &speechv1.StopPhraseReply{Stop: speech.StopPhrase(speech.StopPhrases(cfg), request.GetText())}, nil
	})
}

// StartHere starts voice mode on this computer's microphone and speakers.
func (s *voiceService) StartHere(ctx context.Context, request *speechv1.HereStartRequest) (*speechv1.HereState, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.startedHere.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*speechv1.HereState, error) {
		// A start once begun runs to its end, so a request sent again after a lost connection finds voice mode here as it left it.
		state, err := s.voice.StartHere(context.WithoutCancel(ctx), cfg, request)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, strs.Full(voice.Clean(cfg.Profile(), err.Error())))
		}
		return state, nil
	})
}

// StopHere stops voice mode on this computer.
func (s *voiceService) StopHere(ctx context.Context, request *speechv1.HereStopRequest) (*speechv1.HereState, error) {
	return s.stoppedHere.Once(ctx, "", request.GetRequestId(), func() (*speechv1.HereState, error) {
		state, err := s.voice.StopHere(ctx, request.GetPersist())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, strs.Full(err.Error()))
		}
		return state, nil
	})
}

// HereStatus reports voice mode on this computer.
func (s *voiceService) HereStatus(ctx context.Context, request *speechv1.HereStatusRequest) (*speechv1.HereState, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.voice.Here(ctx, cfg), nil
}
