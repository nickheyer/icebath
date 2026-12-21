// Package server exposes the ConnectRPC service for managing local llama.cpp models and server state.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/server"
	llamacppv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	engine *engine.Engine
}

func Register(registry *server.Registry, cfg *config.Config, e *engine.Engine) {
	registry.Register(&service{config: cfg, engine: e})
}

func (s *service) Mount(services *connect.Server) {
	llamacppv1connect.RegisterLocalModelsServiceHandler(services, s)
}

// Guards keeps to the user what adds a model provider or makes a local model the default for new sessions, as ProviderService.Add and
// SetPrimary are kept: adding a server already running, choosing a downloaded model, and using one, which chooses it once it is ready.
func (s *service) Guards() map[string]string {
	return map[string]string{
		llamacppv1connect.LocalModelsServiceAddServerProcedure: server.CanLower,
		llamacppv1connect.LocalModelsServiceChooseProcedure:    server.CanLower,
		llamacppv1connect.LocalModelsServiceUseProcedure:       server.CanLower,
	}
}

// profile resolves the target profile config, defaulting to the server's active profile.
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, s.config, name)
}

// refuse wraps err as a FailedPrecondition error.
func refuse(err error) error {
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

func (s *service) Overview(ctx context.Context, request *llamacppv1.OverviewRequest) (*llamacppv1.OverviewResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Overview(s.engine.Overview(ctx, cfg), s.engine), nil
}

func (s *service) Catalog(ctx context.Context, request *llamacppv1.CatalogRequest) (*llamacppv1.CatalogResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &llamacppv1.CatalogResponse{}
	for _, f := range s.engine.Fits(ctx, cfg, true) {
		out.Fits = append(out.Fits, &llamacppv1.Fit{Id: f.Offer.Repo.ID, Name: f.Offer.Title(), Description: Described(f.Offer),
			Repo: f.Offer.Repo.ID, Quant: f.Build.Head.Quant, Size: f.Size, Fits: f.Fits, Spilled: f.Spilled, Window: int32(f.Window),
			Speed: f.Speed, Why: f.Why, Recommended: f.Recommended, Reason: f.Reason, Downloaded: f.Downloaded, Needs: f.Needs, Sees: f.Sees})
	}
	return out, nil
}

// Described formats a short summary of Hugging Face downloads, likes, and license for o.
func Described(o engine.Offer) string {
	text := fmt.Sprintf("%s downloads and %s likes on Hugging Face", strs.Thousands(o.Repo.Downloads), strs.Thousands(o.Repo.Likes))
	if o.License != "" {
		text += ", licensed " + o.License
	}
	return text + "."
}

func (s *service) Refresh(ctx context.Context, request *llamacppv1.RefreshRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.engine.RefreshOffers(ctx, cfg); err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	return &llamacppv1.ActionResponse{Said: "Refreshed local models catalog from Hugging Face."}, nil
}

func (s *service) Search(ctx context.Context, request *llamacppv1.SearchRequest) (*llamacppv1.SearchResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repos, err := s.engine.Search(ctx, cfg, request.GetWords())
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	out := &llamacppv1.SearchResponse{}
	for _, r := range repos {
		out.Repos = append(out.Repos, &llamacppv1.Repo{Id: r.ID, Downloads: r.Downloads, Likes: r.Likes, UpdatedUnix: unix(r.Updated),
			Gated: r.Gated})
	}
	return out, nil
}

func (s *service) Files(ctx context.Context, request *llamacppv1.FilesRequest) (*llamacppv1.FilesResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	builds, err := s.engine.Files(ctx, cfg, request.GetRepo())
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	out := &llamacppv1.FilesResponse{License: s.engine.License(ctx, cfg, request.GetRepo())}
	for _, b := range builds {
		out.Builds = append(out.Builds, &llamacppv1.Build{Quant: b.Quant, Paths: b.Paths, Size: b.Size, Fit: b.Fit, Fits: b.Fits})
	}
	return out, nil
}

func (s *service) License(ctx context.Context, request *llamacppv1.LicenseRequest) (*llamacppv1.LicenseResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.LicenseResponse{License: s.engine.License(ctx, cfg, request.GetRepo())}, nil
}

func (s *service) Servers(ctx context.Context, request *llamacppv1.ServersRequest) (*llamacppv1.ServersResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &llamacppv1.ServersResponse{}
	for _, o := range s.engine.Servers(ctx, cfg) {
		out.Servers = append(out.Servers, &llamacppv1.Other{Kind: o.Kind, Address: o.Address, Port: int32(o.Port), Models: o.Models,
			Loaded: o.Loaded, Keyed: o.Keyed, Provider: o.Provider})
	}
	return out, nil
}

func (s *service) AddServer(ctx context.Context, request *llamacppv1.AddServerRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if o, ok := engine.OnPort(s.engine.Servers(ctx, cfg), int(request.GetPort())); ok {
		instance, err := s.engine.AddServer(cfg, o)
		if err != nil {
			return nil, refuse(err)
		}
		return &llamacppv1.ActionResponse{Said: fmt.Sprintf("Added %s provider %s to the profile. Select its models in /model.", o.Kind,
			instance.ID)}, nil
	}
	return nil, refuse(fmt.Errorf("No llama.cpp server responded on localhost port %d.", request.GetPort()))
}

func (s *service) Install(ctx context.Context, request *llamacppv1.InstallRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Install(cfg))}, nil
}

func (s *service) Download(ctx context.Context, request *llamacppv1.DownloadRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	wanted := engine.Wanted{Repo: cmp.Or(request.GetRepo(), request.GetEntry()), Paths: request.GetPaths()}
	if wanted.Repo == "" {
		return nil, server.Refuse(connect.CodeInvalidArgument,
			errors.New("Specify a Hugging Face repository to download."))
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Download(cfg, wanted))}, nil
}

func (s *service) Use(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetModel() == "" {
		return nil, server.Refuse(connect.CodeInvalidArgument, errors.New("Specify a model to use."))
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Use(cfg, request.GetModel()))}, nil
}

func (s *service) Choose(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.engine.Choose(cfg, request.GetModel())
	if err != nil {
		return nil, refuse(err)
	}
	return &llamacppv1.ActionResponse{Said: said}, nil
}

func (s *service) Check(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Check(request.GetModel()))}, nil
}

func (s *service) Load(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Warm(cfg, request.GetModel()))}, nil
}

func (s *service) Unload(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	r, ok := s.engine.Running()
	if !ok {
		return nil, refuse(errors.New("Local model server is not running."))
	}
	if err := s.engine.Unload(ctx, r, request.GetModel()); err != nil {
		return nil, refuse(err)
	}
	return &llamacppv1.ActionResponse{Said: "Unloaded " + request.GetModel() + "."}, nil
}

func (s *service) Delete(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	model, ok := s.engine.Model(request.GetModel())
	if !ok {
		return nil, refuse(fmt.Errorf("Local model %s not found.", request.GetModel()))
	}
	if err := s.engine.Delete(ctx, cfg, model.ID); err != nil {
		return nil, refuse(err)
	}
	return &llamacppv1.ActionResponse{Said: fmt.Sprintf("Deleted %s (%s freed).", model.ID, engine.Size(model.Size))}, nil
}

func (s *service) Start(ctx context.Context, request *llamacppv1.StartRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.JobResponse{Job: Job(s.engine.Serve(cfg))}, nil
}

func (s *service) Stop(ctx context.Context, request *llamacppv1.StopRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !s.engine.Stop(cfg) {
		return &llamacppv1.ActionResponse{Said: "Local model server is not running."}, nil
	}
	return &llamacppv1.ActionResponse{Said: "Stopped local model server."}, nil
}

func (s *service) Retry(ctx context.Context, request *llamacppv1.RetryRequest) (*llamacppv1.ActionResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	s.engine.Retry(request.GetBackend())
	return &llamacppv1.ActionResponse{Said: "Cleared startup failure. Backend will be retried on next server start."}, nil
}

func (s *service) Jobs(ctx context.Context, request *llamacppv1.JobsRequest) (*llamacppv1.JobsResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	out := &llamacppv1.JobsResponse{}
	for _, j := range s.engine.Jobs() {
		out.Jobs = append(out.Jobs, Job(j))
	}
	return out, nil
}

func (s *service) Pause(ctx context.Context, request *llamacppv1.JobRequest) (*llamacppv1.ActionResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	if !s.engine.Pause(request.GetId()) {
		return nil, refuse(errors.New("Job is not running."))
	}
	return &llamacppv1.ActionResponse{Said: "Pausing job. Partial downloads are preserved."}, nil
}

// needs returns an update prompt if m's architecture requires a newer engine build.
func needs(m engine.Model) string {
	if m.Needs == "" {
		return ""
	}
	return fmt.Sprintf("The %s architecture requires llama.cpp %s or newer. Update the engine in Programs.", m.Facts.Architecture, m.Needs)
}

// unix converts t to Unix seconds, or 0 if t is zero.
func unix(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.Unix()
}

// Job converts an engine.Job to its protobuf representation.
func Job(j engine.Job) *llamacppv1.Job {
	return &llamacppv1.Job{Id: j.ID, Kind: j.Kind, Title: j.Title, Model: j.Model, Phase: j.Phase, Detail: j.Detail, Done: j.Done,
		Total: j.Total, Rate: j.Rate, LeftSeconds: int64(j.Left / time.Second), State: j.State, Error: j.Error, StartedUnix: unix(j.Started),
		EndedUnix: unix(j.Ended), Pausable: j.Pausable()}
}

// Overview converts an engine.Overview to its protobuf representation.
func Overview(o engine.Overview, e *engine.Engine) *llamacppv1.OverviewResponse {
	out := &llamacppv1.OverviewResponse{MemoryTotal: o.Memory.Total, MemoryAvailable: o.Memory.Available, Cpu: o.CPU,
		BudgetGpu: o.Budget.Usable, BudgetRam: o.Budget.RAM, Unified: o.Budget.Shared, Choice: o.Choice, Folder: o.Folder,
		FolderSize: o.FolderSize, Free: o.Free, Enabled: o.Enabled, Primary: o.Primary, Unready: o.Unready,
		Battery: &llamacppv1.Battery{Present: o.HasBattery, Percent: int32(o.Battery.Percent), Draining: o.Battery.Draining}}
	for _, g := range o.GPUs {
		out.Gpus = append(out.Gpus, &llamacppv1.Gpu{Name: g.Name, Vendor: g.Vendor, Memory: g.Memory, Free: g.Free, Shared: g.Shared,
			Driver: g.DriverTitle(), Cuda: g.CUDA, Busy: int32(g.Busy)})
	}
	installed := map[string]string{}
	for _, p := range o.Installed {
		installed[p.Backend.Name] = p.Version
	}
	failures := e.Failures()
	for _, step := range o.Ladder {
		out.Ladder = append(out.Ladder, &llamacppv1.Rung{Backend: step.Backend.Name, Title: step.Backend.Title, About: step.Backend.About,
			Why: step.Why, Out: step.Out, Installed: installed[step.Backend.Name], Failed: failures[step.Backend.Name].Reason})
	}
	if o.Picked {
		out.Engine, out.EngineVersion = o.Pick.Backend.Name, o.Pick.Version
	}
	restarts := 0
	for _, at := range e.Deaths() {
		if time.Since(at) < 24*time.Hour {
			restarts++
		}
	}
	out.Server = &llamacppv1.Server{Running: o.Running, Restarts: int32(restarts), Log: e.LogPath()}
	if o.Running {
		out.Server.Pid, out.Server.Port, out.Server.Backend = int32(o.Server.PID), int32(o.Server.Port), o.Server.Backend
		out.Server.Version, out.Server.SinceUnix, out.Server.Most, out.Server.Address = o.Server.Version, unix(o.Server.Since),
			int32(o.Server.Max), o.Server.Base()
	}
	for _, l := range o.Loaded {
		out.Loaded = append(out.Loaded, &llamacppv1.Loaded{Id: l.ID, Status: l.Status, Window: int32(l.Window), Granted: int32(l.Granted),
			Reason: l.Reason, Memory: l.Memory, Spilled: l.Spilled, Layers: int32(l.Layers), Of: int32(l.Of), Stage: l.Progress.Stage,
			Percent: int32(l.Progress.Percent), UsedUnix: unix(l.Used)})
	}
	b := o.Budget
	for _, m := range o.Models {
		model := &llamacppv1.Model{Id: m.ID, Path: m.Path, Size: m.Size, Name: m.Facts.Name, Architecture: m.Facts.Architecture,
			Quant: m.Quant, Trained: m.Facts.Trained, Tools: m.Facts.Abilities.Tools, Thinks: m.Facts.Abilities.Thinks,
			Sees: m.Facts.Projector, Problem: cmp.Or(m.Problem, needs(m)), Entry: m.Repo}
		if model.Quant == "" {
			model.Quant = m.Facts.Quant
		}
		if m.Problem == "" {
			model.Reach = int32(e.Reach(m, b))
		}
		out.Models = append(out.Models, model)
	}
	for _, j := range o.Jobs {
		out.Jobs = append(out.Jobs, Job(j))
	}
	return out
}
