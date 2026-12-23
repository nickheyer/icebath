package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	promptv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
)

// service serves the prompt of a new session and the surfaces it can be built for.
type service struct {
	host   *server.Server
	config *config.Config
	prompt *prompt.Prompt
}

// Register serves PromptService on host.
func Register(host *server.Server, cfg *config.Config, p *prompt.Prompt) {
	host.Register(&service{host: host, config: cfg, prompt: p})
}

func (s *service) Mount(services *connect.Server) {
	promptv1connect.RegisterPromptServiceHandler(services, s)
}

// Surfaces lists the surfaces a session prompt can be built for, the surface of a session whose maker names none, and the surface a
// session the caller starts runs on.
func (s *service) Surfaces(ctx context.Context, _ *promptv1.SurfacesRequest) (*promptv1.SurfacesResponse, error) {
	response := &promptv1.SurfacesResponse{Unstated: surface.Unstated, Caller: s.host.Caller(ctx, "").Stamp()}
	for _, each := range prompt.Surfaces() {
		response.Surfaces = append(response.Surfaces, &promptv1.Surface{Name: each.Name, Title: each.Title})
	}
	return response, nil
}

// Size computes the system prompt, tool definitions, and context file breakdown for a new session, on the surface the request names or
// else on the one a session the caller starts runs on.
func (s *service) Size(ctx context.Context, request *promptv1.SizeRequest) (*promptv1.SizeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	platform := s.host.Caller(ctx, strings.TrimSpace(request.GetPlatform())).Stamp()
	sized, err := s.prompt.Size(ctx, cfg, request.GetDirectory(), platform)
	if err != nil {
		return nil, failure(err)
	}
	response := &promptv1.SizeResponse{Platform: sized.Platform, Model: sized.Model, Chars: sized.Chars, Bytes: sized.Bytes,
		Tools: sized.Tools, ToolBytes: sized.ToolBytes}
	for _, section := range sized.Sections {
		response.Sections = append(response.Sections, part(section))
	}
	for _, tier := range sized.Tiers {
		response.Tiers = append(response.Tiers, part(tier))
	}
	for _, toolset := range sized.Toolsets {
		response.Toolsets = append(response.Toolsets, &promptv1.Toolset{Name: toolset.Name, Tools: toolset.Tools, Bytes: toolset.Bytes})
	}
	for _, source := range sized.Sources {
		response.ContextFiles = append(response.ContextFiles, &promptv1.ContextFile{Label: source.Label, Path: source.Path,
			Chars: int64(source.Chars), Tokens: int64(source.Tokens), Loaded: source.Loaded(), Status: string(source.Status)})
	}
	return response, nil
}

// part returns the wire form of a measured part of the prompt.
func part(measure prompt.Measure) *promptv1.Part {
	return &promptv1.Part{Name: measure.Name, Tier: measure.Tier.String(), Chars: measure.Chars, Bytes: measure.Bytes}
}

// failure maps ErrNoKeeper to Connect CodeFailedPrecondition.
func failure(err error) error {
	if errors.Is(err, prompt.ErrNoKeeper) {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return err
}
