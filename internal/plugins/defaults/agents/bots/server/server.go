package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
)

// The bots as the screens reach them: each request one verb, its answer in the shape of the proto
type service struct {
	config *config.Config
	store  *mail.Store
	verbs  *Verbs
}

// Serves the bots to the screens and gives back the verbs for /bots and the HTTP API
func Register(registry *server.Registry, cfg *config.Config, store *mail.Store, bots *roster.Roster, messages *relay.Relay,
	host *runner.Runner) *Verbs {
	verbs := &Verbs{config: cfg, store: store, bots: bots, relay: messages, host: host}
	registry.Register(&service{config: cfg, store: store, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	botsv1connect.RegisterBotsServiceHandler(services, s)
}

// Closes the file of the messages of the bots as the server stops
func (s *service) Close() error {
	return s.store.Close()
}

// Code the service answers each kind of refusal with
var codes = map[string]connect.Code{relay.CodeNoBot: connect.CodeNotFound, relay.CodeNotFound: connect.CodeNotFound,
	relay.CodeTaken: connect.CodeAlreadyExists, relay.CodeInvalid: connect.CodeInvalidArgument,
	relay.CodeRefused: connect.CodeFailedPrecondition, relay.CodeClosed: connect.CodeUnavailable, relay.CodeBusy: connect.CodeUnavailable}

// The error as the service answers it: a refusal of the bots under the code of its kind, in its own words. Anything else as it is
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if code, ok := codes[Code(err)]; ok {
		return connect.NewError(code, err.Error()).WithCause(err)
	}
	return err
}

// Who asks as the request names them: the profile it names, otherwise the one its window works on, otherwise the one in use
func (s *service) from(ctx context.Context, profile string) (From, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return From{}, err
	}
	return From{Profile: cfg.Profile()}, nil
}

// Seconds of a request as a length of time
func waited(seconds int32) time.Duration {
	return time.Duration(max(seconds, 0)) * time.Second
}

func (s *service) Roster(ctx context.Context, request *botsv1.RosterRequest) (*botsv1.RosterResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, unreached, others, err := s.verbs.Roster(ctx, from)
	if err != nil {
		return nil, failure(err)
	}
	response := &botsv1.RosterResponse{Bots: make([]*botsv1.Bot, len(listed)), Others: others}
	for i, bot := range listed {
		response.Bots[i] = toBot(bot)
	}
	for _, peer := range unreached {
		response.Unreached = append(response.Unreached, &botsv1.Unreached{Peer: peer.Peer, Why: peer.Why})
	}
	return response, nil
}

func (s *service) Bot(ctx context.Context, request *botsv1.BotRequest) (*botsv1.BotResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, messages, err := s.verbs.Bot(ctx, from, request.GetBot(), int(request.GetMessages()))
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.BotResponse{Bot: toBot(listed), Messages: toMessages(messages)}, nil
}

func (s *service) Add(ctx context.Context, request *botsv1.AddRequest) (*botsv1.AddResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, existed, err := s.verbs.Add(ctx, from, request.GetName(), request.Title)
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.AddResponse{Bot: toBot(listed), Existed: existed}, nil
}

func (s *service) Remove(ctx context.Context, request *botsv1.RemoveRequest) (*botsv1.RemoveResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if _, err := s.verbs.Remove(ctx, from, request.GetBot()); err != nil {
		return nil, failure(err)
	}
	return &botsv1.RemoveResponse{}, nil
}

func (s *service) Chat(ctx context.Context, request *botsv1.ChatRequest) (*botsv1.ChatResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	bot, chat, err := s.verbs.Chat(ctx, from, request.GetBot())
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.ChatResponse{Session: chat.GetId(), Profile: bot.Profile}, nil
}

func (s *service) Fresh(ctx context.Context, request *botsv1.FreshRequest) (*botsv1.FreshResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	_, had, err := s.verbs.Fresh(ctx, from, request.GetBot())
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.FreshResponse{Existed: had}, nil
}

func (s *service) Send(ctx context.Context, request *botsv1.SendRequest) (*botsv1.SendResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	sent, replayed, err := s.verbs.Send(ctx, from, request.GetBot(), request.GetText(), request.GetId(), waited(request.GetWait()))
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.SendResponse{Message: toMessage(sent), Existed: replayed}, nil
}

func (s *service) Messages(ctx context.Context, request *botsv1.MessagesRequest) (*botsv1.MessagesResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var before time.Time
	if request.GetBefore() != nil {
		before = request.GetBefore().AsTime()
	}
	messages, err := s.verbs.Messages(ctx, from, request.GetBot(), request.GetStatuses(), int(request.GetLimit()), before)
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.MessagesResponse{Messages: toMessages(messages)}, nil
}

func (s *service) Message(ctx context.Context, request *botsv1.MessageRequest) (*botsv1.MessageResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, err := s.verbs.Message(ctx, from, request.GetId(), waited(request.GetWait()))
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.MessageResponse{Message: toMessage(found)}, nil
}

func (s *service) Stop(ctx context.Context, request *botsv1.StopRequest) (*botsv1.StopResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	stopped, err := s.verbs.Stop(ctx, from, request.GetId(), "")
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.StopResponse{Message: toMessage(stopped)}, nil
}

func (s *service) Resend(ctx context.Context, request *botsv1.ResendRequest) (*botsv1.ResendResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	sent, err := s.verbs.Resend(ctx, from, request.GetId())
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.ResendResponse{Message: toMessage(sent)}, nil
}

func (s *service) Unpause(ctx context.Context, request *botsv1.UnpauseRequest) (*botsv1.UnpauseResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	_, paused, err := s.verbs.Unpause(ctx, from, request.GetBot())
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.UnpauseResponse{Paused: paused}, nil
}

// Runs the words of /bots as the screen sends them: what they answered, or why they did not run, never an error of the call
func (s *service) Command(ctx context.Context, request *botsv1.CommandRequest) (*botsv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, ok, err := s.verbs.Run(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, request.GetWords())
	if err != nil {
		return &botsv1.CommandResponse{Output: err.Error()}, nil
	}
	return &botsv1.CommandResponse{Ok: ok, Output: said}, nil
}
