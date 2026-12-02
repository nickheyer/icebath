package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/transport"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// Helper task that writes what a profile is good at, which the kanban board's orchestrator routes work by
const DescribeTask = "profile_describer"

// Helper task of profile descriptions, registered with the helper models
type Describer struct{}

func (Describer) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: DescribeTask, Title: "Profile summaries", About: "The model that writes what each profile is good at", Order: 90,
		Timeout: 60}}
}

type service struct {
	profiles    *profile.Profiles
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	learned     *auxiliary.State
}

func Register(host *server.Server, p *profile.Profiles, tasks *auxiliary.Registry, providers *provider.Registry, transports *transport.Registry,
	creds *credentials.Registry) {
	host.Register(&service{profiles: p, tasks: tasks, providers: providers, transports: transports, credentials: creds, learned: auxiliary.NewState()})
}

func (s *service) Mount(services *connect.Server) {
	profilev1connect.RegisterProfileServiceHandler(services, s)
}

// Error a caller reads: a request that names no profile it can act on as an invalid argument, a missing one as not found, one already there
// as already existing
func refusal(err error) error {
	if err == nil {
		return nil
	}
	var value *profile.ValueError
	var dist *profile.DistributionError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, fs.ErrExist):
		return connect.NewError(connect.CodeAlreadyExists, err.Error())
	case errors.As(err, &value), errors.As(err, &dist):
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return err
}

// Profile the window of the request works on, the one this server has in use for a caller that names none, which the listing marks active.
// A window whose profile is gone has none, so it can still list the profiles and switch to one
func (s *service) active(ctx context.Context) string {
	if cfg, err := server.Profile(ctx, s.profiles.Config(), ""); err == nil {
		return cfg.Profile()
	}
	return server.Window(ctx)
}

// Profile a request names, the one its window works on when it names none
func (s *service) named(ctx context.Context, name string) string {
	return cmp.Or(strings.TrimSpace(name), s.active(ctx))
}

// Profile as a window reads it, active when it is the profile the window works on, with the windows working on it besides that one
func message(info profile.Info, active string, windows map[string]int) *profilev1.Profile {
	return &profilev1.Profile{Name: info.Name, Active: info.Name == active, Default: info.Default, Path: info.Path, Sticky: info.Sticky,
		Model: info.Model, Provider: info.Provider, Skills: int32(info.Skills), HasEnv: info.HasEnv, HasSoul: info.HasSoul,
		Distribution: info.Distribution, DistributionVersion: info.DistributionVersion, DistributionSource: info.DistributionSource,
		Description: info.Description, DescriptionAuto: info.DescriptionAuto, DisplayName: info.DisplayName, BotTitle: info.BotTitle,
		PreviousNames: info.PreviousNames, Bundled: info.Bundled, SyncImports: info.SyncImports, Windows: int32(windows[info.Name])}
}

func (s *service) show(ctx context.Context, name, active string) (*profilev1.Profile, error) {
	info, err := s.profiles.Info(name)
	if err != nil {
		return nil, refusal(err)
	}
	return message(info, active, s.profiles.Windows(server.WindowID(ctx))), nil
}

func (s *service) List(ctx context.Context, _ *profilev1.ListRequest) (*profilev1.ListResponse, error) {
	infos, err := s.profiles.Infos()
	if err != nil {
		return nil, err
	}
	active, windows := s.active(ctx), s.profiles.Windows(server.WindowID(ctx))
	response := &profilev1.ListResponse{Active: active}
	for _, info := range infos {
		response.Profiles = append(response.Profiles, message(info, active, windows))
	}
	return response, nil
}

func (s *service) Show(ctx context.Context, request *profilev1.ShowRequest) (*profilev1.ShowResponse, error) {
	shown, err := s.show(ctx, s.named(ctx, request.GetName()), s.active(ctx))
	if err != nil {
		return nil, err
	}
	return &profilev1.ShowResponse{Profile: shown}, nil
}

func (s *service) Create(ctx context.Context, request *profilev1.CreateRequest) (*profilev1.CreateResponse, error) {
	// A profile made fresh or as a copy without a source named comes from the profile of the window that asks
	active := s.active(ctx)
	made, err := s.profiles.Create(profile.Request{Name: request.GetName(), Clone: request.GetClone(), From: request.GetFrom(), All: request.GetAll(),
		Channels: request.GetChannels(), SyncImports: request.GetSyncImports(), NoSkills: request.GetNoSkills(), Description: request.GetDescription(),
		Soul: request.GetSoul(), NoCredentials: request.GetNoCredentials(), Model: request.GetModel(), Provider: request.GetProvider(),
		Launch: active})
	if err != nil {
		return nil, refusal(err)
	}
	shown, err := s.show(ctx, made.Name, active)
	if err != nil {
		return nil, err
	}
	return &profilev1.CreateResponse{Profile: shown, Path: made.Path, Source: made.Source, Launch: made.Launch, Seeded: made.Seeded, Notes: made.Notes,
		Warnings: made.Warnings, Keys: made.Keys}, nil
}

// Deletes a profile; while other windows work on it, only once the one asking says to go ahead, and they move to the default profile
func (s *service) Delete(ctx context.Context, request *profilev1.DeleteRequest) (*profilev1.DeleteResponse, error) {
	done, err := s.profiles.Delete(request.GetName(), profile.Asking{Window: server.WindowID(ctx), Others: request.GetOthers()})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.DeleteResponse{Path: done.Path, Done: done.Done, Failed: done.Failed, Settled: done.Settled, Failure: done.Failure,
		Windows: int32(done.Windows)}, nil
}

// Runs this process on the profile, which no other window follows, or makes it the profile a new icebath opens with
func (s *service) Use(ctx context.Context, request *profilev1.UseRequest) (*profilev1.UseResponse, error) {
	use := s.profiles.Use
	switch {
	case request.GetStart():
		use = s.profiles.SetOpening
	case server.Remote(ctx):
		// A window of another process switches only itself: its requests name the profile from now on, and the profile this server has
		// in use stays as it is for every other window
		use = s.profiles.Check
	}
	if err := use(request.GetName()); err != nil {
		return nil, refusal(err)
	}
	// The window works on the profile it switched to from its next request on
	active := s.active(ctx)
	if !request.GetStart() {
		active, _ = profile.Canon(request.GetName())
	}
	shown, err := s.show(ctx, request.GetName(), active)
	if err != nil {
		return nil, err
	}
	return &profilev1.UseResponse{Profile: shown}, nil
}

// Renames a profile; while other windows work on it, only once the one asking says to go ahead, and they follow it to the new name
func (s *service) Rename(ctx context.Context, request *profilev1.RenameRequest) (*profilev1.RenameResponse, error) {
	done, err := s.profiles.Rename(request.GetOld(), request.GetNew(), profile.Asking{Window: server.WindowID(ctx), Others: request.GetOthers()})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.RenameResponse{Path: done.Path, Name: done.Name, Done: done.Done, Failed: done.Failed, Settled: done.Settled,
		Windows: int32(done.Windows)}, nil
}

// Keeps the window that asks counted as working on its profile until the stream ends, however it ends, and tells it each time that profile
// is renamed, which the window follows, or deleted, which moves it to the default profile
func (s *service) Attend(ctx context.Context, request *profilev1.AttendRequest, stream profilev1connect.ProfileServiceAttendServerStream) error {
	attendance, err := s.profiles.Attend(server.WindowID(ctx), s.named(ctx, request.GetProfile()))
	if err != nil {
		return refusal(err)
	}
	defer attendance.Close()
	// The window knows it counts from here on
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-attendance.Ready():
		}
		for _, change := range attendance.Changes() {
			told := &profilev1.AttendResponse{Change: &profilev1.AttendResponse_Renamed{Renamed: change.Renamed}}
			if change.Deleted {
				told.Change = &profilev1.AttendResponse_Deleted{Deleted: true}
			}
			if err := stream.Send(told); err != nil {
				return err
			}
		}
	}
}

// Text the profile's helper model writes for the prompt, on the models of that profile
func (s *service) complete(name string) func(ctx context.Context, system, user string) (string, error) {
	return func(ctx context.Context, system, user string) (string, error) {
		// Asked once the profile is known to be there, under its canonical name
		canon, err := profile.Canon(name)
		if err != nil {
			return "", err
		}
		settings, err := s.profiles.Config().Of(canon)
		if err != nil {
			return "", err
		}
		temperature := 0.3
		client := &auxiliary.Client{Tasks: s.tasks, Config: settings, Providers: s.providers, Transports: s.transports,
			Credentials: s.credentials, State: s.learned}
		return client.Complete(ctx, auxiliary.Request{Task: DescribeTask, Messages: auxiliary.Prompt(system, user), MaxTokens: 400,
			Temperature: &temperature})
	}
}

func (s *service) Describe(ctx context.Context, request *profilev1.DescribeRequest) (*profilev1.DescribeResponse, error) {
	name := request.GetName()
	switch {
	case request.GetAll() && !request.GetAuto():
		return nil, connect.NewError(connect.CodeInvalidArgument, "Every profile at once is described by the helper model. A description you "+
			"write is for one profile.")
	case request.GetAll() && (request.GetText() != "" || name != ""):
		return nil, connect.NewError(connect.CodeInvalidArgument, "Describe every profile or one of them, not both.")
	case !request.GetAll() && name == "":
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the profile to describe.")
	case request.GetText() != "" && request.GetAuto():
		return nil, connect.NewError(connect.CodeInvalidArgument, "Write the description, or have the helper model write it, not both.")
	}
	// A description replaced by no text is taken away
	if !request.GetAuto() && request.GetText() == "" && request.GetOverwrite() {
		if err := s.profiles.SetDescription(name, ""); err != nil {
			return nil, refusal(err)
		}
		return &profilev1.DescribeResponse{Outcomes: []*profilev1.Outcome{{Name: name, Ok: true, Reason: "cleared"}}}, nil
	}
	if !request.GetAuto() && request.GetText() == "" {
		canon, err := profile.Canon(name)
		if err != nil {
			return nil, refusal(err)
		}
		if !s.profiles.Exists(canon) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no profile named %s. Your profiles are in /profiles.", canon))
		}
		meta := profile.ReadMeta(s.profiles.Dir(canon))
		return &profilev1.DescribeResponse{Description: meta.Description, DescriptionAuto: meta.DescriptionAuto}, nil
	}
	if text := request.GetText(); text != "" {
		if err := s.profiles.SetDescription(name, text); err != nil {
			return nil, refusal(err)
		}
		return &profilev1.DescribeResponse{Outcomes: []*profilev1.Outcome{{Name: name, Ok: true, Reason: "described", Description: text}}}, nil
	}
	targets := []string{name}
	if request.GetAll() {
		missing, err := s.profiles.Describable(true)
		if err != nil {
			return nil, err
		}
		targets = missing
	}
	response := &profilev1.DescribeResponse{}
	for _, target := range targets {
		outcome, err := s.profiles.Describe(ctx, target, request.GetOverwrite(), s.complete(target))
		if err != nil {
			return nil, refusal(err)
		}
		response.Outcomes = append(response.Outcomes, &profilev1.Outcome{Name: outcome.Name, Ok: outcome.OK, Reason: outcome.Reason,
			Description: outcome.Description})
	}
	return response, nil
}

func (s *service) PurgeIdentity(_ context.Context, request *profilev1.PurgeIdentityRequest) (*profilev1.PurgeIdentityResponse, error) {
	done, err := s.profiles.PurgeIdentity(request.GetName())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.PurgeIdentityResponse{Failed: done.Failed, Settled: done.Settled}, nil
}

func (s *service) MigrateIdentity(_ context.Context, request *profilev1.MigrateIdentityRequest) (*profilev1.MigrateIdentityResponse, error) {
	done, err := s.profiles.MigrateIdentity(request.GetOld(), request.GetNew())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.MigrateIdentityResponse{Done: done.Done, Failed: done.Failed, Settled: done.Settled}, nil
}

func (s *service) Export(ctx context.Context, request *profilev1.ExportRequest) (*profilev1.ExportResponse, error) {
	name := s.named(ctx, request.GetName())
	data, file, err := s.profiles.Export(name)
	if err != nil {
		return nil, refusal(err)
	}
	canon, _ := profile.Canon(name)
	return &profilev1.ExportResponse{Archive: data, FileName: file, Name: canon}, nil
}

func (s *service) Import(_ context.Context, request *profilev1.ImportRequest) (*profilev1.ImportResponse, error) {
	dir, err := s.profiles.Import(request.GetArchive(), request.GetName())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.ImportResponse{Name: filepath.Base(dir), Path: dir}, nil
}

func manifest(m *profile.Manifest, set map[string]bool) *profilev1.Manifest {
	out := &profilev1.Manifest{Name: m.Name, Version: m.Version, Description: m.Description, Requires: m.Requires, Author: m.Author, License: m.License,
		Owned: m.Owned, Source: m.Source, InstalledAt: m.InstalledAt}
	for _, r := range m.Env {
		requirement := &profilev1.Requirement{Name: r.Name, Description: r.Description, Required: r.Required, Set: set[r.Name]}
		if r.Default != nil {
			if data, err := yaml.Marshal(r.Default); err == nil {
				requirement.Default = strings.TrimSpace(string(data))
			}
		}
		out.Env = append(out.Env, requirement)
	}
	return out
}

func plan(p *profile.Plan) *profilev1.Plan {
	return &profilev1.Plan{Manifest: manifest(p.Manifest, p.Set), Provenance: p.Provenance, Target: p.Target, Existing: p.Existing,
		Distribution: p.Distribution, PreservesConfig: p.PreservesConfig, HasCron: p.HasCron}
}

func (s *service) Plan(ctx context.Context, request *profilev1.PlanRequest) (*profilev1.PlanResponse, error) {
	work, err := os.MkdirTemp("", "icebath_dist_preview_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	found, err := s.profiles.Plan(ctx, request.GetSource(), work, request.GetName())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.PlanResponse{Plan: plan(found)}, nil
}

func (s *service) Install(ctx context.Context, request *profilev1.InstallRequest) (*profilev1.InstallResponse, error) {
	done, err := s.profiles.Install(ctx, request.GetSource(), request.GetName(), request.GetForce())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.InstallResponse{Plan: plan(done)}, nil
}

func (s *service) Update(ctx context.Context, request *profilev1.UpdateRequest) (*profilev1.UpdateResponse, error) {
	done, err := s.profiles.Update(ctx, s.named(ctx, request.GetName()), request.GetForceConfig())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.UpdateResponse{Plan: plan(done)}, nil
}

func (s *service) Info(ctx context.Context, request *profilev1.InfoRequest) (*profilev1.InfoResponse, error) {
	found, err := s.profiles.Manifest(s.named(ctx, request.GetName()))
	if err != nil {
		return nil, refusal(err)
	}
	if found == nil {
		return &profilev1.InfoResponse{}, nil
	}
	return &profilev1.InfoResponse{Found: true, Manifest: manifest(found, nil)}, nil
}

func (s *service) Bundled(ctx context.Context, request *profilev1.BundledRequest) (*profilev1.BundledResponse, error) {
	note, err := s.profiles.SetBundled(s.named(ctx, request.GetName()), request.GetOn())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.BundledResponse{Note: note}, nil
}

// Has the profile keep pulling what the profile of the window that asks imports from other agents, or stop
func (s *service) SyncImports(ctx context.Context, request *profilev1.SyncImportsRequest) (*profilev1.SyncImportsResponse, error) {
	note, err := s.profiles.SetSyncImports(s.named(ctx, request.GetName()), s.active(ctx), request.GetOn())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.SyncImportsResponse{Note: note}, nil
}
