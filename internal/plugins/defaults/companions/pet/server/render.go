package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// size reads the profile's clamped pet size.
func size(cfg *config.Config) float64 {
	return pet.Clamp(cast.ToFloat64(cfg.Get(petconfig.Size)))
}

// Scale stores the profile's pet size, clamped to the supported range, as the one size every pet renderer follows.
func (s *service) Scale(ctx context.Context, request *petv1.ScaleRequest) (*petv1.ScaleResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scale := pet.Clamp(request.GetScale())
	if err := cfg.Change(petconfig.Size, scale); err != nil {
		return nil, err
	}
	s.changed(cfg)
	return &petv1.ScaleResponse{Scale: scale}, nil
}

// packed packs an RGBA pixel as 0xRRGGBBAA.
func packed(px [4]uint8) uint32 {
	return uint32(px[0])<<24 | uint32(px[1])<<16 | uint32(px[2])<<8 | uint32(px[3])
}

// kittyWanted reports whether a client asking for graphics gets kitty frames: the rendering setting names kitty, or is automatic
// and the client's terminal speaks the kitty protocol.
func kittyWanted(cfg *config.Config, request *petv1.CellsRequest) bool {
	if !request.GetGraphics() {
		return false
	}
	drawing := strings.TrimSpace(cfg.GetString(petconfig.Drawing))
	return drawing == pictures.Kitty || (drawing == "" || drawing == pictures.Auto) && request.GetTerminal() == pictures.ProtocolKittyCells
}

// Cells renders one animation state of the profile's pet on the server, for clients that cannot decode sprite sheets: colored
// half-block cells, or kitty placeholder frames when the client asks for graphics and its terminal supports them.
func (s *service) Cells(ctx context.Context, request *petv1.CellsRequest) (*petv1.CellsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	chosen, ok := s.store.Chosen(cfg)
	if !ok || !cfg.GetBool(petconfig.Enabled) || cfg.GetString(petconfig.Drawing) == pictures.Off {
		return &petv1.CellsResponse{}, nil
	}
	data, err := readSheet(chosen)
	if err != nil {
		log.Debug().Err(err).Str("pet", chosen.Name).Msg("Failed to read the pet's sprite sheet")
		return &petv1.CellsResponse{}, nil
	}
	sheet, err := pet.Decode(data)
	if err != nil {
		log.Debug().Err(err).Str("pet", chosen.Name).Msg("Failed to decode the pet's sprite sheet")
		return &petv1.CellsResponse{}, nil
	}
	state := pet.State(cmp.Or(strings.TrimSpace(request.GetState()), string(pet.Idle)))
	frames := sheet.Frames(state)
	if len(frames) == 0 {
		frames = sheet.Frames(pet.Idle)
	}
	box := sheet.Bounds()
	scale := size(cfg)
	response := &petv1.CellsResponse{Enabled: true, Name: chosen.Name, Title: chosen.Title, State: string(state), Scale: scale,
		FrameMs: int32(pet.Frame.Milliseconds())}
	if kittyWanted(cfg, request) {
		id := pet.KittyID(chosen.Name)
		encoded, cols, rows, err := pet.Kitty(frames, box, scale, id)
		if err != nil {
			log.Debug().Err(err).Str("pet", chosen.Name).Msg("Failed to encode kitty pet frames, sending cells instead")
		} else if len(encoded) > 0 {
			response.Graphics, response.ImageId, response.Color = pictures.Kitty, id, pet.KittyColor(id)
			response.Cols, response.Rows, response.Placeholder = int32(cols), int32(rows), pet.Placeholder(cols, rows)
			for _, frame := range encoded {
				response.Frames = append(response.Frames, &petv1.CellFrame{Kitty: frame})
			}
			return response, nil
		}
	}
	cols := min(int(request.GetCols()), pet.MostCols)
	if cols <= 0 {
		cols = pet.Cols(scale, cfg.GetInt(petconfig.Width))
	}
	grids, rows := pet.Grid(frames, box, cols)
	response.Cols, response.Rows = int32(cols), int32(rows)
	for _, grid := range grids {
		frame := &petv1.CellFrame{}
		for _, line := range grid {
			row := &petv1.CellRow{Cells: make([]*petv1.Cell, len(line))}
			for i, cell := range line {
				row.Cells[i] = &petv1.Cell{Top: packed(cell.Top), Bottom: packed(cell.Bottom)}
			}
			frame.Rows = append(frame.Rows, row)
		}
		response.Frames = append(response.Frames, frame)
	}
	return response, nil
}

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
