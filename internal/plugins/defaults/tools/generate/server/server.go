package server

import (
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
)

type service struct {
	config    *config.Config
	services  *generation.Generation
	providers *provider.Registry
}

func Register(registry *server.Registry, cfg *config.Config, services *generation.Generation, providers *provider.Registry) {
	registry.Register(&service{config: cfg, services: services, providers: providers})
}

func (s *service) Mount(services *connect.Server) {
	generatev1connect.RegisterGenerateServiceHandler(services, s)
}

// Kind a request names, pictures unless it names videos
func kind(k generatev1.Kind) generation.Kind {
	if k == generatev1.Kind_KIND_VIDEO {
		return generation.Video
	}
	return generation.Image
}

var states = map[generation.State]generatev1.State{
	generation.InUse:        generatev1.State_STATE_IN_USE,
	generation.Ready:        generatev1.State_STATE_READY,
	generation.Free:         generatev1.State_STATE_FREE,
	generation.NeedsKey:     generatev1.State_STATE_NEEDS_KEY,
	generation.NotConnected: generatev1.State_STATE_NOT_CONNECTED,
	generation.NeedsSetup:   generatev1.State_STATE_NEEDS_SETUP,
}

func (s *service) List(ctx context.Context, request *generatev1.ListRequest) (*generatev1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	k := kind(request.GetKind())
	if request.GetBare() {
		response := &generatev1.ListResponse{}
		for _, svc := range s.services.Making(cfg, k) {
			response.Services = append(response.Services, &generatev1.Service{Name: svc.Name, Title: svc.Title, Description: svc.About(k),
				Section: svc.Section(k), ModelSetting: svc.ModelSetting(k), Key: svc.Setup.Key})
		}
		return response, nil
	}
	standing := s.services.Standing(cfg, k)
	response := &generatev1.ListResponse{Chosen: generation.Chosen(cfg, k), On: generation.On(cfg, k), Hindrance: standing.Hindrance()}
	serving := standing.Serving()
	providers := s.accounts(cfg)
	for i, svc := range standing.Services {
		state := standing.State(i)
		entry := &generatev1.Service{Name: svc.Name, Title: svc.Title, Description: svc.About(k), State: states[state], Words: state.String(),
			Chosen: svc.Name == response.Chosen, Section: svc.Section(k), ModelSetting: svc.ModelSetting(k), Key: svc.Setup.Key, Link: svc.Setup.Link}
		if svc.Name == serving {
			response.Serving = svc.Title
		}
		providers.of(svc, entry)
		if k == generation.Video {
			entry.Notes = svc.Videos.Takes(cfg).Notes
		} else {
			entry.Notes = svc.Images.Takes(cfg).Notes
		}
		response.Services = append(response.Services, entry)
	}
	return response, nil
}

// The providers of a profile as one list read the services' accounts from: of each kind, the first provider of the profile in the order
// they are listed, and the name a kind is shown by when the profile has none
type accounts struct {
	providers *provider.Registry
	first     map[string]provider.Instance
	titles    map[string]string
}

// The providers of the profile, read once for every service a list shows
func (s *service) accounts(cfg *config.Config) *accounts {
	a := &accounts{providers: s.providers, first: map[string]provider.Instance{}, titles: map[string]string{}}
	for _, instance := range s.providers.Instances(cfg) {
		if _, seen := a.first[instance.Spec.Name]; instance.Known && !seen {
			a.first[instance.Spec.Name] = instance
		}
	}
	return a
}

// The provider of the profile whose account a service uses, the first of its kinds the profile has. The kind a user adds when it has none
func (a *accounts) of(svc generation.Service, entry *generatev1.Service) {
	kinds := svc.Setup.Providers
	if len(kinds) == 0 {
		return
	}
	entry.ProviderKind = kinds[0]
	for _, k := range kinds {
		if instance, ok := a.first[k]; ok {
			entry.Provider, entry.ProviderTitle = instance.ID, instance.Label()
			return
		}
	}
	title, known := a.titles[kinds[0]]
	if !known {
		if spec, ok := a.providers.Spec(kinds[0]); ok {
			title = spec.DisplayName
		}
		a.titles[kinds[0]] = title
	}
	entry.ProviderTitle = title
}

func (s *service) Models(ctx context.Context, request *generatev1.ModelsRequest) (*generatev1.ModelsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	k := kind(request.GetKind())
	svc, ok := s.services.Service(cfg, k, request.GetService())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "No image or video service is called “"+request.GetService()+"”.")
	}
	var models []generation.Model
	response := &generatev1.ModelsResponse{}
	if k == generation.Video {
		models, response.Default = svc.Videos.Models(ctx, cfg), svc.Videos.Default(ctx, cfg)
	} else {
		models, response.Default = svc.Images.Models(ctx, cfg), svc.Images.Default(ctx, cfg)
	}
	for _, m := range models {
		strengths := m.Strengths
		if m.Deprecated {
			strengths = strings.TrimSpace("Deprecated. " + strengths)
		}
		lo, hi := m.MinDuration, m.MaxDuration
		if len(m.Durations) > 0 {
			lo, hi = slices.Min(m.Durations), slices.Max(m.Durations)
		}
		response.Models = append(response.Models, &generatev1.Model{Id: m.ID, Title: m.Title, Speed: m.Speed, Strengths: strengths, Price: m.Price,
			Modalities: m.Modalities, MinDuration: int32(lo), MaxDuration: int32(hi)})
	}
	return response, nil
}

func (s *service) Choose(ctx context.Context, request *generatev1.ChooseRequest) (*generatev1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	k := kind(request.GetKind())
	if err := s.services.Choose(cfg, k, request.GetService()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &generatev1.ChooseResponse{Note: s.services.Note(cfg, k, generation.Chosen(cfg, k))}, nil
}

func (s *service) Videos(ctx context.Context, request *generatev1.VideosRequest) (*generatev1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := generation.SetVideos(cfg, request.GetOn()); err != nil {
		return nil, err
	}
	note := "Videos are off now, so the agent can't make them."
	if request.GetOn() {
		note = "Videos are on now, so the agent can make them."
	}
	return &generatev1.ChooseResponse{Note: note}, nil
}
