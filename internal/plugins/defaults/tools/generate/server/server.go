package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	services  *generation.Generation
	providers *provider.Registry
	// journal is the image debug log shared with image_generate.
	journal *tools.Journal
	// What GenerateService does that /images and /videos do too.
	verbs *Verbs
	// Answers of Generate requests that carried a request ID
	generated server.Receipts[*generatev1.GenerateResponse]
}

// Verbs is what GenerateService does to choose services and models and to preview images, shared with /images and /videos so the
// RPCs and the slash commands run the same code.
type Verbs struct {
	services *generation.Generation
	// Session stores, to find the session an image preview is for.
	sessions *sessions.Registry
	// Terminal host, to tell where a session's commands run and map its sandbox paths to this computer.
	terminal *terminal.Terminal
	// Tool registry, whose guards say which files a session may not read.
	guard *tools.Registry
}

// Register mounts GenerateService and returns its verbs, which /images and /videos run too.
func Register(registry *server.Registry, cfg *config.Config, services *generation.Generation, providers *provider.Registry, journal *tools.Journal,
	stores *sessions.Registry, host *terminal.Terminal, guard *tools.Registry) *Verbs {
	verbs := &Verbs{services: services, sessions: stores, terminal: host, guard: guard}
	registry.Register(&service{config: cfg, services: services, providers: providers, journal: journal, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	generatev1connect.RegisterGenerateServiceHandler(services, s)
}

// Guards keeps to the user choosing the image or video service, which receives the agent's prompts on the profile's keys, its model,
// and turning video generation on or off, which gives the agent a tool: what a ConfigService write of the settings they write needs, as
// SpeechService.Choose and ToolService.Turn need it.
func (s *service) Guards() map[string]string {
	return map[string]string{
		generatev1connect.GenerateServiceChooseProcedure: server.CanLower,
		generatev1connect.GenerateServiceModelProcedure:  server.CanLower,
		generatev1connect.GenerateServiceVideosProcedure: server.CanLower,
	}
}

// kind converts a proto Kind enum to generation.Kind, defaulting to images.
func kind(k generatev1.Kind) generation.Kind {
	if k == generatev1.Kind_KIND_VIDEO {
		return generation.Video
	}
	return generation.Image
}

// protoState converts a generation.State to its proto State, or the zero State for a value it does not know.
func protoState(state generation.State) generatev1.State {
	switch state {
	case generation.InUse:
		return generatev1.State_STATE_IN_USE
	case generation.Ready:
		return generatev1.State_STATE_READY
	case generation.Free:
		return generatev1.State_STATE_FREE
	case generation.NeedsKey:
		return generatev1.State_STATE_NEEDS_KEY
	case generation.NotConnected:
		return generatev1.State_STATE_NOT_CONNECTED
	case generation.NeedsSetup:
		return generatev1.State_STATE_NEEDS_SETUP
	}
	return 0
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
		entry := &generatev1.Service{Name: svc.Name, Title: svc.Title, Description: svc.About(k), State: protoState(state), Words: state.String(),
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

// accounts indexes the first configured provider instance per provider kind for a profile.
type accounts struct {
	providers *provider.Registry
	first     map[string]provider.Instance
	titles    map[string]string
}

// accounts builds an accounts lookup for cfg.
func (s *service) accounts(cfg *config.Config) *accounts {
	a := &accounts{providers: s.providers, first: map[string]provider.Instance{}, titles: map[string]string{}}
	for _, instance := range s.providers.Instances(cfg) {
		if _, seen := a.first[instance.Spec.Name]; instance.Known && !seen {
			a.first[instance.Spec.Name] = instance
		}
	}
	return a
}

// of populates entry's provider fields from the first matching configured provider instance or spec display name.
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
	return s.verbs.Models(ctx, cfg, kind(request.GetKind()), request.GetService())
}

// named returns the service of kind called name, or the service in use for kind when name is empty.
func (v *Verbs) named(cfg *config.Config, k generation.Kind, name string) (generation.Service, error) {
	if strings.TrimSpace(name) == "" {
		svc, err := v.services.Active(cfg, k)
		if err != nil {
			return generation.Service{}, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return svc, nil
	}
	svc, ok := v.services.Service(cfg, k, strings.ToLower(strings.TrimSpace(name)))
	if !ok {
		return generation.Service{}, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No %s service is called %q.", k, name))
	}
	return svc, nil
}

// models returns what svc lists for kind k and the model it uses when none is chosen.
func models(ctx context.Context, cfg *config.Config, svc generation.Service, k generation.Kind) ([]generation.Model, string) {
	var list func(context.Context, *config.Config) []generation.Model
	var fallback func(context.Context, *config.Config) string
	switch {
	case k == generation.Video && svc.Videos != nil:
		list, fallback = svc.Videos.Models, svc.Videos.Default
	case k == generation.Image && svc.Images != nil:
		list, fallback = svc.Images.Models, svc.Images.Default
	}
	var listed []generation.Model
	var chosen string
	if list != nil {
		listed = list(ctx, cfg)
	}
	if fallback != nil {
		chosen = strings.TrimSpace(fallback(ctx, cfg))
	}
	return listed, chosen
}

// Models lists the models the service of kind k called name offers, or those of the service in use when name is empty, fetched live
// where the service lists them live.
func (v *Verbs) Models(ctx context.Context, cfg *config.Config, k generation.Kind, name string) (*generatev1.ModelsResponse, error) {
	svc, err := v.named(cfg, k, name)
	if err != nil {
		return nil, err
	}
	listed, fallback := models(ctx, cfg, svc, k)
	response := &generatev1.ModelsResponse{Default: fallback}
	for _, m := range listed {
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

func (s *service) Model(ctx context.Context, request *generatev1.ModelRequest) (*generatev1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.verbs.Model(ctx, cfg, kind(request.GetKind()), request.GetService(), request.GetModel())
	if err != nil {
		return nil, err
	}
	return &generatev1.ChooseResponse{Note: note}, nil
}

// Model sets the model the service of kind k called name (the service in use when name is empty) makes with, and says what it set. A
// model the service lists is matched by its ID in any letter case, a service that lists none takes the ID as given, and an empty
// model goes back to the service's default.
func (v *Verbs) Model(ctx context.Context, cfg *config.Config, k generation.Kind, name, model string) (string, error) {
	svc, err := v.named(cfg, k, name)
	if err != nil {
		return "", err
	}
	key := svc.ModelSetting(k)
	if key == "" {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("%s has no model to choose for %s.", svc.Title, strs.Plural(string(k))))
	}
	model = strings.TrimSpace(model)
	if model == "" {
		if err := cfg.Change(key, nil); err != nil {
			return "", err
		}
		_, fallback := models(ctx, cfg, svc, k)
		if fallback == "" {
			return svc.Title + " makes " + strs.Plural(string(k)) + " with its default model.", nil
		}
		return svc.Title + " makes " + strs.Plural(string(k)) + " with its default model, " + fallback + ".", nil
	}
	if listed, _ := models(ctx, cfg, svc, k); len(listed) > 0 {
		found, ok := generation.FindModel(listed, model)
		if !ok {
			return "", connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s does not list model %q. Its models are %s.", svc.Title, model,
				strs.AndMore(modelIDs(listed), 12)))
		}
		model = found.ID
	}
	if err := cfg.Change(key, model); err != nil {
		return "", err
	}
	return svc.Title + " makes " + strs.Plural(string(k)) + " with " + model + ".", nil
}

// modelIDs returns the IDs of listed.
func modelIDs(listed []generation.Model) []string {
	ids := make([]string, len(listed))
	for i, m := range listed {
		ids[i] = m.ID
	}
	return ids
}

func (s *service) Choose(ctx context.Context, request *generatev1.ChooseRequest) (*generatev1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.verbs.Choose(cfg, kind(request.GetKind()), request.GetService())
	if err != nil {
		return nil, err
	}
	return &generatev1.ChooseResponse{Note: note}, nil
}

// Choose selects the service of kind k called name, or the first ready one when name is empty or "auto", and says what it chose.
func (v *Verbs) Choose(cfg *config.Config, k generation.Kind, name string) (string, error) {
	if err := v.services.Choose(cfg, k, name); err != nil {
		return "", connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return v.services.Note(cfg, k, generation.Chosen(cfg, k)), nil
}

func (s *service) Videos(ctx context.Context, request *generatev1.VideosRequest) (*generatev1.ChooseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.verbs.Videos(cfg, request.GetOn())
	if err != nil {
		return nil, err
	}
	return &generatev1.ChooseResponse{Note: note}, nil
}

// Videos turns video generation on or off and says which.
func (v *Verbs) Videos(cfg *config.Config, on bool) (string, error) {
	if err := generation.SetVideos(cfg, on); err != nil {
		return "", err
	}
	if on {
		return "Video generation enabled.", nil
	}
	return "Video generation disabled.", nil
}
