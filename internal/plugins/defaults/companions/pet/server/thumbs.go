package server

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/server"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
)

// Thumb returns a small PNG of a pet's first idle frame for pickers, from the installed pet or its catalog sprite sheet.
func (s *service) Thumb(ctx context.Context, request *petv1.ThumbRequest) (*petv1.ThumbResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(request.GetName())
	data, err := s.store.Thumb(ctx, cfg, name, request.GetAddress())
	if err != nil {
		log.Debug().Err(err).Str("pet", name).Msg("Failed to make a pet thumbnail")
		return &petv1.ThumbResponse{Name: name}, nil
	}
	return &petv1.ThumbResponse{Ok: true, Name: name, Png: data}, nil
}
