package server

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	engine *engine.Engine
	verbs  *Verbs
	// Answers of the requests that carried a request ID and started or resumed a job, kept by profile, call and what the call names
	jobs server.Receipts[*llamacppv1.JobResponse]
	// Answers of the requests that carried a request ID and changed something at once, kept by profile, call and what the call names
	actions server.Receipts[*llamacppv1.ActionResponse]
}

// scoped joins the profile a request acts for, the call it is and what it names into the scope its request ID is kept under.
func scoped(parts ...string) string {
	return strings.Join(parts, "\x00")
}

func Register(registry *server.Registry, cfg *config.Config, e *engine.Engine, verbs *Verbs) {
	registry.Register(&service{config: cfg, engine: e, verbs: verbs})
}

func (s *service) Mount(services *connect.Server) {
	llamacppv1connect.RegisterLocalModelsServiceHandler(services, s)
}

// Guards keeps to the user what adds a model provider or makes a local model the default for new sessions, as ProviderService.Add and
// SetPrimary are kept: adding a server already running, choosing a downloaded model, using one, which chooses it once it is ready,
// and resuming a job, which may be a use job.
func (s *service) Guards() map[string]string {
	return map[string]string{
		llamacppv1connect.LocalModelsServiceAddServerProcedure: server.CanLower,
		llamacppv1connect.LocalModelsServiceChooseProcedure:    server.CanLower,
		llamacppv1connect.LocalModelsServiceUseProcedure:       server.CanLower,
		llamacppv1connect.LocalModelsServiceResumeProcedure:    server.CanLower,
	}
}

// profile resolves the target profile config, defaulting to the server's active profile.
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, s.config, name)
}

func (s *service) Overview(ctx context.Context, request *llamacppv1.OverviewRequest) (*llamacppv1.OverviewResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Overview(s.verbs.Overview(ctx, cfg), s.engine), nil
}

func (s *service) Catalog(ctx context.Context, request *llamacppv1.CatalogRequest) (*llamacppv1.CatalogResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Catalog(s.verbs.Catalog(ctx, cfg)), nil
}

// Catalog converts catalog fits to their protobuf representation.
func Catalog(fits []engine.Fit) *llamacppv1.CatalogResponse {
	out := &llamacppv1.CatalogResponse{}
	for _, f := range fits {
		out.Fits = append(out.Fits, &llamacppv1.Fit{Id: f.Offer.Repo.ID, Name: f.Offer.Title(), Description: Described(f.Offer),
			Repo: f.Offer.Repo.ID, Quant: f.Build.Head.Quant, Size: f.Size, Fits: f.Fits, Spilled: f.Spilled, Window: int32(f.Window),
			Speed: f.Speed, Why: f.Why, Recommended: f.Recommended, Reason: f.Reason, Downloaded: f.Downloaded, Needs: f.Needs, Sees: f.Sees})
	}
	return out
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
	return said(s.verbs.Refresh(ctx, cfg))
}

func (s *service) Search(ctx context.Context, request *llamacppv1.SearchRequest) (*llamacppv1.SearchResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repos, err := s.verbs.Search(ctx, cfg, request.GetWords())
	if err != nil {
		return nil, err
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
	builds, license, err := s.verbs.Files(ctx, cfg, request.GetRepo())
	if err != nil {
		return nil, err
	}
	out := &llamacppv1.FilesResponse{License: license}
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
	license, err := s.verbs.License(ctx, cfg, request.GetRepo())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.LicenseResponse{License: license}, nil
}

func (s *service) Servers(ctx context.Context, request *llamacppv1.ServersRequest) (*llamacppv1.ServersResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &llamacppv1.ServersResponse{}
	for _, o := range s.verbs.Servers(ctx, cfg) {
		out.Servers = append(out.Servers, &llamacppv1.Other{Kind: o.Kind, Address: o.Address, Port: int32(o.Port), Models: o.Models,
			Loaded: o.Loaded, Keyed: o.Keyed, Provider: o.Provider})
	}
	return out, nil
}

// AddServer adds a llama.cpp server on this computer to the profile as a model provider. A request whose request ID an earlier one
// carried gets that one's answer without a second provider, and an add that began finishes when its caller leaves.
func (s *service) AddServer(ctx context.Context, request *llamacppv1.AddServerRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "AddServer", strconv.Itoa(int(request.GetPort())))
	return s.actions.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.ActionResponse, error) {
		return said(s.verbs.AddServer(context.WithoutCancel(ctx), cfg, int(request.GetPort())))
	})
}

// Install starts a job that installs the best engine. A request whose request ID an earlier one carried gets that one's job.
func (s *service) Install(ctx context.Context, request *llamacppv1.InstallRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.jobs.Once(ctx, scoped(cfg.Profile(), "Install"), request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return &llamacppv1.JobResponse{Job: Job(s.verbs.Install(cfg))}, nil
	})
}

// Download starts a job that downloads a model. A request whose request ID an earlier one carried gets that one's job.
func (s *service) Download(ctx context.Context, request *llamacppv1.DownloadRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repo := cmp.Or(request.GetRepo(), request.GetEntry())
	scope := scoped(cfg.Profile(), "Download", repo, strings.Join(request.GetPaths(), "\x00"))
	return s.jobs.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return started(s.verbs.Download(cfg, repo, request.GetPaths()))
	})
}

// Use starts a job that makes a model the default for new sessions. A request whose request ID an earlier one carried gets that one's
// job.
func (s *service) Use(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Use", request.GetModel())
	return s.jobs.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return started(s.verbs.Use(cfg, request.GetModel()))
	})
}

// Choose makes a downloaded model the default for new sessions. A request whose request ID an earlier one carried gets that one's answer.
func (s *service) Choose(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Choose", request.GetModel())
	return s.actions.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.ActionResponse, error) {
		return said(s.verbs.Choose(cfg, request.GetModel()))
	})
}

// Check starts a job that verifies a model's files. A request whose request ID an earlier one carried gets that one's job.
func (s *service) Check(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Check", request.GetModel())
	return s.jobs.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return started(s.verbs.Check(request.GetModel()))
	})
}

// Load starts a job that loads a model into the server. A request whose request ID an earlier one carried gets that one's job.
func (s *service) Load(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Load", request.GetModel())
	return s.jobs.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return started(s.verbs.Load(cfg, request.GetModel()))
	})
}

// Unload unloads a model from the server. A request whose request ID an earlier one carried gets that one's answer without a second
// unload, and an unload that began finishes when its caller leaves.
func (s *service) Unload(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Unload", request.GetModel())
	return s.actions.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.ActionResponse, error) {
		return said(s.verbs.Unload(context.WithoutCancel(ctx), request.GetModel()))
	})
}

// Delete unloads a model and deletes its files. A request whose request ID an earlier one carried gets that one's answer instead of
// finding the model gone, and a delete that began finishes when its caller leaves.
func (s *service) Delete(ctx context.Context, request *llamacppv1.ModelRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Delete", request.GetModel())
	return s.actions.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.ActionResponse, error) {
		return said(s.verbs.Delete(context.WithoutCancel(ctx), cfg, request.GetModel()))
	})
}

// Start starts a job that starts the server. A request whose request ID an earlier one carried gets that one's job.
func (s *service) Start(ctx context.Context, request *llamacppv1.StartRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.jobs.Once(ctx, scoped(cfg.Profile(), "Start"), request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return &llamacppv1.JobResponse{Job: Job(s.verbs.Start(cfg))}, nil
	})
}

func (s *service) Stop(ctx context.Context, request *llamacppv1.StopRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &llamacppv1.ActionResponse{Said: s.verbs.Stop(cfg)}, nil
}

func (s *service) Retry(ctx context.Context, request *llamacppv1.RetryRequest) (*llamacppv1.ActionResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	return said(s.verbs.Retry(request.GetBackend()))
}

func (s *service) Jobs(ctx context.Context, request *llamacppv1.JobsRequest) (*llamacppv1.JobsResponse, error) {
	if _, err := s.profile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	return Jobs(s.verbs.Jobs()), nil
}

// Jobs converts engine jobs to their protobuf representation.
func Jobs(jobs []engine.Job) *llamacppv1.JobsResponse {
	out := &llamacppv1.JobsResponse{}
	for _, j := range jobs {
		out.Jobs = append(out.Jobs, Job(j))
	}
	return out
}

// Pause pauses a running job. A request whose request ID an earlier one carried gets that one's answer instead of finding the job no
// longer running.
func (s *service) Pause(ctx context.Context, request *llamacppv1.PauseRequest) (*llamacppv1.ActionResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Pause", request.GetId())
	return s.actions.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.ActionResponse, error) {
		return said(s.verbs.Pause(request.GetId()))
	})
}

// Resume starts a paused or failed job again. A request whose request ID an earlier one carried gets that one's job instead of finding
// it running.
func (s *service) Resume(ctx context.Context, request *llamacppv1.ResumeRequest) (*llamacppv1.JobResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), "Resume", request.GetId())
	return s.jobs.Once(ctx, scope, request.GetRequestId(), func() (*llamacppv1.JobResponse, error) {
		return started(s.verbs.Resume(cfg, request.GetId()))
	})
}

// said answers a verb's sentence, or its refusal.
func said(text string, err error) (*llamacppv1.ActionResponse, error) {
	if err != nil {
		return nil, err
	}
	return &llamacppv1.ActionResponse{Said: text}, nil
}

// started answers the job a verb started, or its refusal.
func started(j engine.Job, err error) (*llamacppv1.JobResponse, error) {
	if err != nil {
		return nil, err
	}
	return &llamacppv1.JobResponse{Job: Job(j)}, nil
}

// needs returns an update prompt if m's architecture requires a newer engine build.
func needs(m engine.Model) string {
	if m.Needs == "" {
		return ""
	}
	return fmt.Sprintf("The %s architecture requires llama.cpp %s or newer. Update the engine with /programs update.", m.Facts.Architecture, m.Needs)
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
		EndedUnix: unix(j.Ended), Pausable: j.Pausable(), Resumable: j.Resumable()}
}

// Rungs converts the engine ladder to its protobuf representation, with the installed version and the startup failure of each engine
// and the package that installs it.
func Rungs(ladder []llamacpppackages.Step, picks []engine.Pick, failures map[string]engine.Failure) []*llamacppv1.Rung {
	installed := map[string]string{}
	for _, p := range picks {
		installed[p.Backend.Name] = p.Version
	}
	var out []*llamacppv1.Rung
	for _, step := range ladder {
		out = append(out, &llamacppv1.Rung{Backend: step.Backend.Name, Title: step.Backend.Title, About: step.Backend.About, Why: step.Why,
			Out: step.Out, Installed: installed[step.Backend.Name], Failed: failures[step.Backend.Name].Reason, Package: step.Backend.Package})
	}
	return out
}

// Overview converts an engine.Overview to its protobuf representation.
func Overview(o engine.Overview, e *engine.Engine) *llamacppv1.OverviewResponse {
	out := &llamacppv1.OverviewResponse{MemoryTotal: o.Memory.Total, MemoryAvailable: o.Memory.Available, Cpu: o.CPU,
		BudgetGpu: o.Budget.Usable, BudgetRam: o.Budget.RAM, Unified: o.Budget.Shared, Choice: o.Choice, Folder: o.Folder,
		FolderSize: o.FolderSize, Free: o.Free, Enabled: o.Enabled, Primary: o.Primary, Unready: o.Unready,
		Battery: &llamacppv1.Battery{Present: o.HasBattery, Percent: int32(o.Battery.Percent), Draining: o.Battery.Draining},
		Ladder:  Rungs(o.Ladder, o.Installed, e.Failures())}
	for _, g := range o.GPUs {
		out.Gpus = append(out.Gpus, &llamacppv1.Gpu{Name: g.Name, Vendor: g.Vendor, Memory: g.Memory, Free: g.Free, Shared: g.Shared,
			Driver: g.DriverTitle(), Cuda: g.CUDA, Busy: int32(g.Busy)})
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
	out.Jobs = Jobs(o.Jobs).GetJobs()
	return out
}
