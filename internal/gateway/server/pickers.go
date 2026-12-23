package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Pickers lists the chats a profile can reach for settings that pick one.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: gatewayconfig.PickChat, Custom: true, Search: true, Choices: s.pickChats}}
}

// pickChats lists the chats of the app the question names by their address inside that app, or the chats of every connected app by
// their full target when it names none.
func (s *service) pickChats(ctx context.Context, cfg *config.Config, asked config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	add := func(place gateway.Place, value, group string) {
		badge := ""
		if place.Home {
			badge = "Home"
		}
		result.Options = append(result.Options, config.PickerOption{Value: value, Title: cmp.Or(place.Chat.Title, value), About: value,
			Group: group, Badge: badge})
	}
	if asked.Param == "" {
		for _, place := range s.gateway.Places(ctx, cfg.Profile()) {
			add(place, place.Target, cmp.Or(place.AppTitle, place.App))
		}
		return result, nil
	}
	platform, ok := s.gateway.Platform(cfg, asked.Param)
	if !ok {
		result.Note = "There is no chat app named " + asked.Param + "."
		return result, nil
	}
	title := cmp.Or(platform.Title, platform.Name)
	for _, place := range s.gateway.PlacesOf(ctx, cfg.Profile(), platform) {
		add(place, strings.TrimPrefix(place.Target, platform.Name+":"), title)
	}
	if len(result.Options) == 0 {
		result.Note = "No chats were found for " + title + ". Type a chat ID."
	}
	return result, nil
}
