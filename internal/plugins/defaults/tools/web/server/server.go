package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	webv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/web/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/web/v1/webv1connect"
)

type service struct {
	config   *config.Config
	backends *web.Registry
}

func Register(registry *server.Registry, cfg *config.Config, backends *web.Registry) {
	registry.Register(&service{config: cfg, backends: backends})
	// Route direct config writes for web backend keys through choose() so conflicting overrides are cleared.
	for key, use := range map[string]web.Use{webconfig.Backend: web.Both, webconfig.SearchBackend: web.Searches, webconfig.ExtractBackend: web.Pages} {
		cfg.Guard(key, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
			return choose(cfg, backends, key, use, value)
		}})
	}
}

// choose validates and applies a backend selection, preserving ${VAR} references as written.
func choose(cfg *config.Config, backends *web.Registry, key string, use web.Use, value any) (bool, error) {
	name, ok := value.(string)
	if !ok || strings.TrimSpace(name) == "" {
		return false, nil
	}
	used, _ := cfg.Expanded(name).(string)
	if _, err := backends.Choose(cfg, strings.TrimSpace(used), use, ""); err != nil {
		return true, err
	}
	if config.Referencing(name) {
		return true, cfg.Set(key, name)
	}
	return true, nil
}

func (s *service) Mount(services *connect.Server) {
	webv1connect.RegisterWebServiceHandler(services, s)
}

// Guards keeps choosing the web search service to the user, as a ConfigService write of the backend settings Choose writes is kept and as
// SpeechService.Choose is: the chosen service receives the agent's searches and the pages it reads, on the profile's keys.
func (s *service) Guards() map[string]string {
	return map[string]string{
		webv1connect.WebServiceChooseProcedure: server.CanLower,
	}
}

func (s *service) List(ctx context.Context, request *webv1.ListRequest) (*webv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Snapshot backend availability once for the full response.
	read := s.backends.Read(cfg)
	response := &webv1.ListResponse{
		Backend:        web.Main(cfg),
		SearchBackend:  web.Chosen(cfg, webconfig.SearchBackend),
		ExtractBackend: web.Chosen(cfg, webconfig.ExtractBackend),
		Available:      read.Available(cfg),
		Free:           web.FreeOn(cfg),
		Tiers:          map[string]string{},
		Serving:        read.InUse(cfg),
	}
	// Report configured tiers using their unexpanded written values.
	tiers, _ := cfg.Written(webconfig.ProviderTier).(map[string]any)
	for name, tier := range tiers {
		if text, ok := tier.(string); ok {
			response.Tiers[name] = text
		}
	}
	for _, backend := range read.Backends(cfg) {
		standing := read.Standing(cfg, backend)
		entry := &webv1.Backend{
			Name:        backend.Name,
			Title:       backend.Title,
			Description: backend.About,
			Search:      backend.Search != nil,
			Extract:     backend.Extract != nil,
			Ready:       backend.Set(cfg),
			Free:        backend.FreeReady(cfg),
			Tier:        web.Tier(cfg, backend.Name),
			Searching:   standing.Searching,
			Reading:     standing.Reading,
			Rotating:    standing.Rotating,
			Explicit:    backend.Explicit,
			Settings:    backend.Settings,
			State:       standing.State,
			Usable:      standing.Usable,
		}
		if len(backend.Settings) > 0 {
			if section, _, ok := cfg.Setting(backend.Settings[0]); ok {
				entry.Section = section.Key
			}
		}
		for _, plan := range backend.Plans {
			// Infer what input a plan requires from its target setting or sign-in prompt.
			needs := webv1.Needs_NEEDS_NOTHING
			switch _, setting, known := cfg.Setting(plan.Key); {
			case known && setting.Secret:
				needs = webv1.Needs_NEEDS_API_KEY
			case plan.Key != "":
				needs = webv1.Needs_NEEDS_ADDRESS
			case plan.Prompt != "":
				needs = webv1.Needs_NEEDS_SIGN_IN
			}
			entry.Plans = append(entry.Plans, &webv1.Plan{Title: plan.Title, Badge: plan.Badge, Description: plan.About, Tier: plan.Tier, Key: plan.Key,
				Prompt: plan.Prompt, Link: plan.Link, Needs: needs, SignIn: plan.SignIn})
		}
		response.Backends = append(response.Backends, entry)
	}
	return response, nil
}

// uses returns the internal web.Use constant for a proto Use enum, and web.Unchanged for an unspecified or unknown one.
func uses(use webv1.Use) web.Use {
	switch use {
	case webv1.Use_USE_BOTH:
		return web.Both
	case webv1.Use_USE_SEARCH:
		return web.Searches
	case webv1.Use_USE_PAGES:
		return web.Pages
	}
	return web.Unchanged
}

func (s *service) Choose(ctx context.Context, request *webv1.ChooseRequest) (*webv1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.backends.Choose(cfg, request.GetBackend(), uses(request.GetUse()), request.GetPlan())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &webv1.ChooseResponse{Note: note}, nil
}
