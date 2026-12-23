package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging/send"
	"github.com/lotekrelay/icebath/v2/internal/server"
	messagingv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/messaging/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/messaging/v1/messagingv1connect"
)

type service struct {
	config *config.Config
	// Chat app registry whose gateway host sends.
	apps *gateway.Registry
	// Answers of the Send and React requests that carried a request ID, so a request sent again gets the first answer instead of
	// posting or reacting twice
	sent    server.Receipts[*messagingv1.SendResponse]
	reacted server.Receipts[*messagingv1.ReactResponse]
}

// Register registers the messaging service, which sends to connected chat apps from outside a chat.
func Register(registry *server.Registry, cfg *config.Config, apps *gateway.Registry) {
	registry.Register(&service{config: cfg, apps: apps})
}

func (s *service) Mount(services *connect.Server) {
	messagingv1connect.RegisterMessagingServiceHandler(services, s)
}

// refused converts a send failure into a Connect error with the code a client branches on.
func refused(err error) error {
	if refusal, ok := errors.AsType[*send.Refusal](err); ok {
		return connect.NewError(map[send.Why]connect.Code{send.Unset: connect.CodeInvalidArgument, send.Away: connect.CodeFailedPrecondition,
			send.Offline: connect.CodeUnavailable, send.Unknown: connect.CodeNotFound, send.Failed: connect.CodeUnavailable}[refusal.Why],
			refusal.Text)
	}
	return connect.NewError(connect.CodeUnavailable, err.Error())
}

// here reports whether the caller is a local process owned by this user on this host (server.Local).
// Password-authenticated clients and web front ends may connect remotely.
func here(ctx context.Context) bool {
	return server.Local(ctx)
}

// Send sends a message to a target as the profile's chat apps. It sends once per request ID, and to its end even when the caller stops
// waiting, so a request sent again gets the first answer and the chat gets the message once.
func (s *service) Send(ctx context.Context, request *messagingv1.SendRequest) (*messagingv1.SendResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !here(ctx) && gateway.LocalFiles(request.GetSubject()+"\n"+request.GetMessage()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Files on the server's computer can be sent only from a client on that "+
			"computer. Send a link to the file instead.")
	}
	asked := cfg.Profile() + "\x00" + strings.TrimSpace(request.GetTarget())
	return s.sent.Once(ctx, asked, request.GetRequestId(), func() (*messagingv1.SendResponse, error) {
		sent, err := send.Message(context.WithoutCancel(ctx), cfg, s.apps.Host(), send.Ask{Target: request.GetTarget(),
			Message: request.GetMessage(), Subject: request.GetSubject(), Mentions: request.GetMentions()})
		if err != nil {
			return nil, refused(err)
		}
		place := sent.Place
		return &messagingv1.SendResponse{Target: place.Target, MessageId: sent.Sent.ID(), Home: place.Home, ChatId: place.Chat.ID,
			Mirrored: sent.Told, Dropped: sent.Dropped}, nil
	})
}

// Targets lists the destinations the profile's chat apps can send to, optionally for one app.
func (s *service) Targets(ctx context.Context, request *messagingv1.TargetsRequest) (*messagingv1.TargetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	places, platforms, err := send.Places(ctx, cfg, s.apps.Host(), request.GetPlatform())
	if err != nil {
		return nil, refused(err)
	}
	out := &messagingv1.TargetsResponse{Platforms: platforms}
	for _, place := range places {
		out.Targets = append(out.Targets, &messagingv1.Target{Target: place.Target, Platform: place.App, PlatformTitle: place.AppTitle,
			Name: place.Chat.Title, Kind: place.Chat.Kind, Topic: place.Chat.Topic, Home: place.Home})
	}
	return out, nil
}

// React adds or removes an emoji reaction on a message, defaulting to the latest message from a person in the chat. It reacts once per
// request ID, and to its end even when the caller stops waiting, so a request sent again gets the first answer, on the same message.
func (s *service) React(ctx context.Context, request *messagingv1.ReactRequest) (*messagingv1.ReactResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	aim, emoji := strings.TrimSpace(request.GetTarget()), strings.TrimSpace(request.GetEmoji())
	if aim == "" || emoji == "" && !request.GetRemove() {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give the chat as a target and the emoji to react with.")
	}
	host := s.apps.Host()
	if host == nil {
		return nil, refused(send.Stopped())
	}
	if why := send.AwayText(cfg); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, why)
	}
	return s.reacted.Once(ctx, cfg.Profile()+"\x00"+aim, request.GetRequestId(), func() (*messagingv1.ReactResponse, error) {
		place, message, err := host.Mark(context.WithoutCancel(ctx), cfg.Profile(), aim, strings.TrimSpace(request.GetMessageId()), emoji,
			request.GetRemove())
		if err != nil {
			if errors.Is(err, gateway.ErrNoMarks) {
				return nil, connect.NewError(connect.CodeFailedPrecondition, place.AppTitle+" does not support bot message reactions.")
			}
			return nil, connect.NewError(connect.CodeUnavailable, "The reaction failed. "+err.Error())
		}
		return &messagingv1.ReactResponse{Target: place.Target, MessageId: message}, nil
	})
}
