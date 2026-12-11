package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/server"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
)

// controlling is the gateway's chat controls behind the Mute and Pause RPCs and the mute and pause fields of listings.
type controlling interface {
	MuteHolder(profile, app string, chat gateway.Chat) (string, error)
	Muted(profile, app string, chat gateway.Chat) gateway.Mute
	SetMute(profile, app string, chat gateway.Chat, at time.Time, length time.Duration) (gateway.Mute, error)
	Unmute(profile, app string, chat gateway.Chat, at time.Time) (bool, error)
	Paused(profile, app string) (bool, string)
	PauseApp(profile, app, by string, pause bool) (string, error)
}

// controls returns the gateway's chat controls, or false when the host offers none.
func (s *service) controls() (controlling, bool) {
	c, ok := s.gateway.(controlling)
	return c, ok
}

// chatAt parses a chat address ("chat" or "chat:thread") for platform the way deliveries address it.
func chatAt(platform gateway.Platform, address string) gateway.Chat {
	address = strings.TrimSpace(address)
	if platform.Address != nil {
		return platform.Address(address)
	}
	chat, thread, _ := strings.Cut(address, ":")
	return gateway.Chat{ID: strings.TrimSpace(chat), Thread: strings.TrimSpace(thread)}
}

// muteOf fills the mute fields of a listed chat from the records of the bot that serves it to profile.
func (s *service) muteOf(profile, app string, out *gatewayv1.Chat, chat gateway.Chat) {
	c, ok := s.controls()
	if !ok {
		return
	}
	holder, err := c.MuteHolder(profile, app, chat)
	if err != nil {
		return
	}
	state := c.Muted(holder, app, chat)
	out.Muted = state.On
	if state.On && !state.Until.IsZero() {
		out.MutedUntil = timestamppb.New(state.Until)
	}
}

// pauseOf fills the pause and attempt fields of a listed chat app.
func (s *service) pauseOf(profile string, status gateway.Status, out *gatewayv1.App) {
	out.Attempts = int32(status.Tries)
	// A chat app failing for longer than the reconnect alert time needs attention; reconnecting continues (gateway recovery.go).
	out.Attention = status.Attention
	if !status.Failing.IsZero() {
		out.Failing = timestamppb.New(status.Failing)
	}
	if c, ok := s.controls(); ok {
		out.Paused, _ = c.Paused(profile, status.Platform.Name)
	}
}

func (s *service) Mute(ctx context.Context, request *gatewayv1.MuteRequest) (*gatewayv1.MuteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	c, ok := s.controls()
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, "Chat mutes are not available in this icebath instance.")
	}
	platform, ok := s.gateway.Platform(cfg, request.GetApp())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("Unknown chat app %s.", request.GetApp()))
	}
	chat := chatAt(platform, request.GetChat())
	if chat.ID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the chat to mute as chat or chat:thread.")
	}
	// Mutes belong to the bot that receives the chat, which for a profile using another profile's account is that profile's.
	holder, err := c.MuteHolder(cfg.Profile(), platform.Name, chat)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err.Error())
	}
	now := time.Now()
	if request.GetOff() {
		ended, err := c.Unmute(holder, platform.Name, chat, now)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error())
		}
		response := &gatewayv1.MuteResponse{Message: "The chat is no longer muted."}
		if !ended {
			response.Message = "The chat was not muted."
		}
		if state := c.Muted(holder, platform.Name, chat); state.On {
			response.Muted = true
			response.Message = "The chat stays muted because the whole chat around this thread is muted."
			if !state.Until.IsZero() {
				response.Until = timestamppb.New(state.Until)
			}
		}
		return response, nil
	}
	length := request.GetDuration().AsDuration()
	if length < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A mute cannot last a negative time.")
	}
	state, err := c.SetMute(holder, platform.Name, chat, now, length)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error())
	}
	response := &gatewayv1.MuteResponse{Muted: true, Message: "The chat is muted until it is unmuted."}
	if !state.Until.IsZero() {
		response.Until = timestamppb.New(state.Until)
		response.Message = "The chat is muted until " + state.Until.Local().Format(time.DateTime) + "."
	}
	return response, nil
}

func (s *service) Pause(ctx context.Context, request *gatewayv1.PauseRequest) (*gatewayv1.PauseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	c, ok := s.controls()
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, "Pausing chat app reconnection is not available in this icebath instance.")
	}
	said, err := c.PauseApp(cfg.Profile(), request.GetApp(), "an app connected to icebath", request.GetPaused())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &gatewayv1.PauseResponse{Message: said}, nil
}
