package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/server"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
)

// hatching converts a hatchery.Hatch into its protobuf representation.
func hatching(it hatchery.Hatch) *petv1.Hatching {
	out := &petv1.Hatching{Id: it.ID, Concept: it.Concept, Style: it.Style, Looks: int32(it.Looks), Title: it.Title, Service: it.Service,
		Model: it.Model, Price: it.Price, State: it.State, Picked: int32(it.Picked), Rows: it.Rows, Done: int32(it.Done), Total: int32(it.Total),
		Step: it.Step, Error: it.Error, Warnings: it.Warnings, Images: int32(it.Images), Pet: it.Pet, Created: timestamppb.New(it.Created),
		Updated: timestamppb.New(it.Updated), Looking: it.Looking}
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
	return answer(s.hatches.Start(ctx, cfg, request.GetConcept(), request.GetStyle(), int(request.GetLooks()), request.GetTitle(),
		looking(cfg, request.Looking)))
}

// Hatches lists all hatches for the profile.
func (s *service) Hatches(ctx context.Context, request *petv1.HatchesRequest) (*petv1.HatchesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &petv1.HatchesResponse{}
	for _, it := range s.hatches.List(cfg.Profile()) {
		response.Hatches = append(response.Hatches, hatching(it))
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

// Look returns a candidate look image or the completed pet spritesheet.
func (s *service) Look(ctx context.Context, request *petv1.LookRequest) (*petv1.LookResponse, error) {
	if _, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	read := func() ([]byte, error) { return s.hatches.Look(request.GetId(), int(request.GetLook())) }
	if request.GetSheet() {
		read = func() ([]byte, error) { return s.hatches.Sheet(request.GetId()) }
	}
	data, err := read()
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Hatch image not found.")
	}
	return &petv1.LookResponse{Data: data}, nil
}

// Pick selects a candidate look and generates its animation poses.
func (s *service) Pick(ctx context.Context, request *petv1.PickRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return answer(s.hatches.Pick(cfg, request.GetId(), int(request.GetLook())))
}

// Another generates an additional candidate look.
func (s *service) Another(ctx context.Context, request *petv1.HatchIdRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return answer(s.hatches.Another(cfg, request.GetId()))
}

// Keep saves the hatched pet and selects it if requested.
func (s *service) Keep(ctx context.Context, request *petv1.KeepRequest) (*petv1.KeepResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	it, installed, err := s.hatches.Keep(request.GetId(), request.GetTitle())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	if request.GetChoose() {
		if err := choose(cfg, installed.Name); err != nil {
			return nil, err
		}
	}
	s.changed(cfg, installed.Name)
	return &petv1.KeepResponse{Hatch: hatching(it), Pet: s.pet(installed)}, nil
}

// Discard cancels an active hatch or deletes a finished hatch.
func (s *service) Discard(ctx context.Context, request *petv1.HatchIdRequest) (*petv1.HatchResponse, error) {
	if _, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	return answer(s.hatches.Discard(request.GetId()))
}

// Resume continues a stopped or failed hatch.
func (s *service) Resume(ctx context.Context, request *petv1.HatchIdRequest) (*petv1.HatchResponse, error) {
	cfg, _, err := s.hatchOf(ctx, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	return answer(s.hatches.Resume(cfg, request.GetId()))
}
