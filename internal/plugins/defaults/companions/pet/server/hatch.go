package server

import (
	"bytes"
	"context"
	"fmt"
	"image/png"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/server"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// hatching converts a hatchery.Hatch into its protobuf representation.
func hatching(it hatchery.Hatch) *petv1.Hatching {
	done, total := it.Progress()
	out := &petv1.Hatching{Id: it.ID, Concept: it.Concept, Style: it.Style, Looks: int32(it.Looks), Title: it.Title, Service: it.Service,
		Model: it.Model, Price: it.Price, State: it.State, Picked: int32(it.Picked), Rows: it.Rows, Done: int32(it.Done), Total: int32(it.Total),
		Step: it.Step, Error: it.Error, Warnings: it.Warnings, Images: int32(it.Images), Pet: it.Pet, Created: timestamppb.New(it.Created),
		Updated: timestamppb.New(it.Updated), Looking: it.Looking, Ended: it.Ended(), PhaseDone: int32(done), PhaseTotal: int32(total),
		Summary: it.Summary()}
	for _, look := range it.Drawn {
		out.Drawn = append(out.Drawn, int32(look))
	}
	return out
}

// hatchOf loads the profile config and hatch by ID, rejecting hatches from other profiles as not found.
func (s *service) hatchOf(ctx context.Context, profile, id string) (*config.Config, hatchery.Hatch, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, hatchery.Hatch{}, err
	}
	it, err := s.hatches.Get(id)
	if err != nil || it.Profile != cfg.Profile() {
		return nil, hatchery.Hatch{}, connect.NewError(connect.CodeNotFound, "No hatch found with that ID in this profile.")
	}
	return cfg, it, nil
}

// looking reports whether the hatch should generate looking poses, falling back to the profile setting.
func looking(cfg *config.Config, asked *bool) bool {
	if asked != nil {
		return *asked
	}
	return cfg.GetBool(petconfig.HatchLooking)
}

// answer wraps a hatch mutation result into a HatchResponse or precondition error.
func answer(it hatchery.Hatch, err error) (*petv1.HatchResponse, error) {
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	return &petv1.HatchResponse{Hatch: hatching(it)}, nil
}

// Quote returns the estimated cost for hatching with the profile settings or a reason why it cannot.
func (s *service) Quote(ctx context.Context, request *petv1.QuoteRequest) (*petv1.QuoteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	quote := s.hatches.Quote(ctx, cfg, int(request.GetLooks()), looking(cfg, request.Looking))
	return &petv1.QuoteResponse{Service: quote.Service, Title: quote.Title, Model: quote.Model, Price: quote.Price, Least: int32(quote.Least),
		Most: int32(quote.Most), Problem: quote.Problem}, nil
}

// Hatch starts hatching the described pet.
func (s *service) Hatch(ctx context.Context, request *petv1.HatchRequest) (*petv1.HatchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.hatched.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*petv1.HatchResponse, error) {
		return answer(s.hatches.Start(context.WithoutCancel(ctx), cfg, request.GetConcept(), request.GetStyle(), int(request.GetLooks()),
			request.GetTitle(), looking(cfg, request.Looking)))
	})
}

// Hatches lists the hatches of the profile newest first, or only those that have not ended when asked.
func (s *service) Hatches(ctx context.Context, request *petv1.HatchesRequest) (*petv1.HatchesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &petv1.HatchesResponse{}
	for _, it := range s.hatches.List(cfg.Profile()) {
		if !request.GetActive() || !it.Ended() {
			response.Hatches = append(response.Hatches, hatching(it))
		}
	}
	return response, nil
}

// Follow streams the initial hatch state and subsequent updates until the hatch finishes or the client disconnects.
func (s *service) Follow(ctx context.Context, request *petv1.HatchIdRequest, stream petv1connect.PetServiceFollowServerStream) error {
	if _, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId()); err != nil {
		return err
	}
	return s.hatches.Watch(ctx, request.GetId(), func(it hatchery.Hatch) error {
		return stream.Send(&petv1.HatchResponse{Hatch: hatching(it)})
	})
}

// Look returns the completed pet spritesheet, or a candidate look read through the bounded reader with its opaque part, cropped to
// that part when asked.
func (s *service) Look(ctx context.Context, request *petv1.LookRequest) (*petv1.LookResponse, error) {
	if _, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	if request.GetSheet() {
		data, err := s.hatches.Sheet(request.GetId())
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, "The hatch has no sprite sheet yet.")
		}
		response := &petv1.LookResponse{Data: data}
		if _, width, height, err := pictures.Probe(data); err == nil {
			response.Width, response.Height = int32(width), int32(height)
		}
		return response, nil
	}
	data, err := s.hatches.Look(request.GetId(), int(request.GetLook()))
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Hatch image not found.")
	}
	img, opaque, err := pet.ReadLook(data)
	if err != nil {
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Sprintf("The look could not be read: %s", said(err)))
	}
	if !request.GetCrop() {
		return &petv1.LookResponse{Data: data, Opaque: rect(opaque), Width: int32(img.Rect.Dx()), Height: int32(img.Rect.Dy())}, nil
	}
	if opaque.Empty() {
		opaque = img.Rect
	}
	cropped := pet.NRGBA(img.SubImage(opaque))
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, cropped); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("The look could not be encoded as PNG: %v.", err))
	}
	return &petv1.LookResponse{Data: encoded.Bytes(), Opaque: rect(cropped.Rect), Width: int32(cropped.Rect.Dx()),
		Height: int32(cropped.Rect.Dy())}, nil
}

// Pick selects a candidate look and generates its animation poses.
func (s *service) Pick(ctx context.Context, request *petv1.PickRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return s.picked.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*petv1.HatchResponse, error) {
		return answer(s.hatches.Pick(cfg, request.GetId(), int(request.GetLook())))
	})
}

// Another generates an additional candidate look.
func (s *service) Another(ctx context.Context, request *petv1.HatchRunRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return s.drawn.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*petv1.HatchResponse, error) {
		return answer(s.hatches.Another(cfg, request.GetId()))
	})
}

// Keep saves the hatched pet as an installed pet.
func (s *service) Keep(ctx context.Context, request *petv1.KeepRequest) (*petv1.KeepResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return s.kept.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*petv1.KeepResponse, error) {
		it, installed, err := s.hatches.Keep(request.GetId(), request.GetTitle())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
		}
		s.changed(installed.Name)
		return &petv1.KeepResponse{Hatch: hatching(it), Pet: s.pet(installed)}, nil
	})
}

// Discard cancels an active hatch or deletes a finished hatch.
func (s *service) Discard(ctx context.Context, request *petv1.HatchIdRequest) (*petv1.HatchResponse, error) {
	if _, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	return answer(s.hatches.Discard(request.GetId()))
}

// Resume continues a stopped or failed hatch.
func (s *service) Resume(ctx context.Context, request *petv1.HatchRunRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return s.resumed.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*petv1.HatchResponse, error) {
		return answer(s.hatches.Resume(cfg, request.GetId()))
	})
}
