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

// ConnectRPC handler for bot roster and message operations
type service struct {
	config *config.Config
	store  *mail.Store
	verbs  *Verbs
}

// Register mounts the BotsService ConnectRPC handler and returns the shared Verbs layer for /bots and HTTP routes.
func Register(registry *server.Registry, cfg *config.Config, store *mail.Store, bots *roster.Roster, messages *relay.Relay,
	host *runner.Runner) *Verbs {
	verbs := &Verbs{config: cfg, store: store, bots: bots, relay: messages, host: host}
	registry.Register(&service{config: cfg, store: store, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	botsv1connect.RegisterBotsServiceHandler(services, s)
}

// Offers tells clients that this server adds the bot teammate protocol to every bot session itself, so a client never writes it into
// a persona.
func (s *service) Offers() server.Offers {
	return server.Offers{Features: []string{"bot_mode_protocol"}}
}

// Closes the bot mail store when the server shuts down.
func (s *service) Close() error {
	return s.store.Close()
}

// connectCode returns the Connect error code matching a bot API refusal code, and reports false when the code is unknown.
func connectCode(code string) (connect.Code, bool) {
	switch code {
	case relay.CodeNoBot, relay.CodeNotFound:
		return connect.CodeNotFound, true
	case relay.CodeTaken:
		return connect.CodeAlreadyExists, true
	case relay.CodeInvalid:
		return connect.CodeInvalidArgument, true
	case relay.CodeRefused:
		return connect.CodeFailedPrecondition, true
	case relay.CodeClosed, relay.CodeBusy:
		return connect.CodeUnavailable, true
	case relay.CodeDenied:
		return connect.CodePermissionDenied, true
	}
	return 0, false
}

// Converts a bot refusal error into a ConnectRPC error with the matching status code.
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if code, ok := connectCode(Code(err)); ok {
		return connect.NewError(code, err.Error()).WithCause(err)
	}
	return err
}

// Resolves the caller profile from the request, falling back to the context or active profile. A connection whose ticket reaches one
// profile is scoped to it.
func (s *service) from(ctx context.Context, profile string) (From, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return From{}, err
	}
	return From{Profile: cfg.Profile(), Scoped: confined(ctx)}, nil
}

// confined reports whether the request's connection was authenticated by a ticket that reaches a single profile.
func confined(ctx context.Context) bool {
	grant, ok := server.Granted(ctx)
	return ok && grant.Scope != server.ScopeHost
}

// Converts an integer seconds count into a non-negative duration.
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
	return &botsv1.BotResponse{Bot: toBot(listed), Messages: toMessages(messages, s.verbs.States(ctx, messages...))}, nil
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
	return &botsv1.SendResponse{Message: toStated(sent, s.verbs.States(ctx, sent)), Existed: replayed}, nil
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
	return &botsv1.MessagesResponse{Messages: toMessages(messages, s.verbs.States(ctx, messages...))}, nil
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
	return &botsv1.MessageResponse{Message: toStated(found, s.verbs.States(ctx, found))}, nil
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
	return &botsv1.StopResponse{Message: toStated(stopped, s.verbs.States(ctx, stopped))}, nil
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
	return &botsv1.ResendResponse{Message: toStated(sent, s.verbs.States(ctx, sent))}, nil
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

// Command executes a /bots command string and returns its formatted output without failing the RPC on command errors.
func (s *service) Command(ctx context.Context, request *botsv1.CommandRequest) (*botsv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, ok, err := s.verbs.Run(ctx, From{Profile: cfg.Profile(), Session: request.GetSession(), Scoped: confined(ctx)}, request.GetWords())
	if err != nil {
		return &botsv1.CommandResponse{Output: err.Error()}, nil
	}
	return &botsv1.CommandResponse{Ok: ok, Output: said}, nil
}

func (s *service) Deliveries(ctx context.Context, request *botsv1.DeliveriesRequest) (*botsv1.DeliveriesResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	bot, rows, err := s.verbs.Deliveries(ctx, from, request.GetBot())
	if err != nil {
		return nil, failure(err)
	}
	response := &botsv1.DeliveriesResponse{Sender: bot.Profile, Deliveries: make([]*botsv1.Delivery, len(rows))}
	for i, row := range rows {
		response.Deliveries[i] = toDelivery(row)
	}
	return response, nil
}

func (s *service) Sync(ctx context.Context, request *botsv1.SyncRequest) (*botsv1.SyncResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	rows := make([]mail.Link, len(request.GetAgents()))
	for i, agent := range request.GetAgents() {
		rows[i] = fromAgent(agent)
	}
	count, err := s.verbs.Sync(ctx, from, rows)
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.SyncResponse{Count: int32(count)}, nil
}

func (s *service) Drain(ctx context.Context, request *botsv1.DrainRequest) (*botsv1.DrainResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	carried, err := s.verbs.Drain(ctx, from)
	if err != nil {
		return nil, failure(err)
	}
	response := &botsv1.DrainResponse{Envelopes: make([]*botsv1.Envelope, len(carried))}
	for i, c := range carried {
		response.Envelopes[i] = toEnvelope(c)
	}
	return response, nil
}

// Outbox streams the relayed message counts a client watches to know when to drain.
func (s *service) Outbox(ctx context.Context, request *botsv1.OutboxRequest, out botsv1connect.BotsServiceOutboxServerStream) error {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	return failure(s.verbs.Outbox(ctx, from, func(counts mail.Outbox) error {
		return out.Send(&botsv1.OutboxResponse{Pending: int32(counts.Pending), Claimed: int32(counts.Claimed),
			Stopping: int32(counts.Stopping)})
	}))
}

func (s *service) Reply(ctx context.Context, request *botsv1.ReplyRequest) (*botsv1.ReplyResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	done, err := s.verbs.Reply(ctx, from, request.GetId(), request.GetReply(), request.GetError(), request.GetReason())
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.ReplyResponse{Message: toMessage(done)}, nil
}

func (s *service) Deliver(ctx context.Context, request *botsv1.DeliverRequest) (*botsv1.DeliverResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	carry := Carry{ID: request.GetId(), Bot: request.GetBot(), Text: request.GetText(), Handle: request.GetFromHandle(),
		Name: request.GetFromName(), Connection: request.GetFromConnection(), Hops: int(request.GetHops())}
	sent, replayed, err := s.verbs.Deliver(ctx, from, carry, min(waited(request.GetWait()), relay.MostWait))
	if err != nil {
		return nil, failure(err)
	}
	return &botsv1.DeliverResponse{Message: toStated(sent, s.verbs.States(ctx, sent)), Existed: replayed}, nil
}
