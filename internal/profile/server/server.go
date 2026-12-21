package server

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/describe"
	"github.com/nickheyer/icebath/v2/internal/server"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

type service struct {
	profilev1connect.UnimplementedProfileServiceHandler
	host      *server.Server
	profiles  *profile.Profiles
	describer *describe.Describer
}

func Register(host *server.Server, p *profile.Profiles, describer *describe.Describer) {
	host.Register(&service{host: host, profiles: p, describer: describer})
}

// Busy reports why no profile folder the caller reaches may move or be deleted right now, for a client that checks what it leaves
// behind before it moves to another server. Work holding a profile the caller's ticket does not reach is no work of the caller's, and
// its reason names that profile, so it is left out.
func (s *service) Busy(ctx context.Context) server.Work {
	names, err := s.profiles.List()
	if err != nil {
		return server.Work{}
	}
	for _, name := range names {
		if !server.Reaches(ctx, name) {
			continue
		}
		if why := s.profiles.Holds(name); why != "" {
			return server.Work{Held: why}
		}
	}
	return server.Work{}
}

// Guards admits a ticket-authenticated connection to these writes only with the matching grant: creating, importing or installing a
// profile, or renaming and deleting the profile that the registry grant binds.
func (s *service) Guards() map[string]string {
	return map[string]string{
		profilev1connect.ProfileServiceCreateProcedure:  "profiles:create",
		profilev1connect.ProfileServiceImportProcedure:  "profiles:create",
		profilev1connect.ProfileServiceInstallProcedure: "profiles:create",
		profilev1connect.ProfileServiceRenameProcedure:  "profiles:registry",
		profilev1connect.ProfileServiceDeleteProcedure:  "profiles:registry",
	}
}

// reach refuses a request whose connection ticket does not reach the profile name; the request's own profile field is confined by the
// server, but names carried in other fields are checked here.
func reach(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if canon, err := profile.Canon(name); err == nil {
		name = canon
	}
	if server.Reaches(ctx, name) {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, "This connection's ticket does not reach the profile "+name+".")
}

func (s *service) Mount(services *connect.Server) {
	profilev1connect.RegisterProfileServiceHandler(services, s)
}

// refusal maps profile errors to Connect status codes.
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

// active returns the profile for the request window, falling back to the window profile when that profile is missing.
func (s *service) active(ctx context.Context) string {
	if cfg, err := server.Profile(ctx, s.profiles.Config(), ""); err == nil {
		return cfg.Profile()
	}
	return server.Window(ctx)
}

// named returns the trimmed profile name, defaulting to the window's active profile.
func (s *service) named(ctx context.Context, name string) string {
	return cmp.Or(strings.TrimSpace(name), s.active(ctx))
}

// message converts profile.Info to the protobuf Profile representation for the requesting window.
func message(info profile.Info, active string, windows map[string]int) *profilev1.Profile {
	return &profilev1.Profile{Name: info.Name, Active: info.Name == active, Default: info.Default, Path: info.Path, Sticky: info.Sticky,
		Model: info.Model, Provider: info.Provider, Skills: int32(info.Skills), HasEnv: info.HasEnv, HasSoul: info.HasSoul,
		Distribution: info.Distribution, DistributionVersion: info.DistributionVersion, DistributionSource: info.DistributionSource,
		DisplayName: info.DisplayName, BotTitle: info.BotTitle,
		PreviousNames: info.PreviousNames, Bundled: info.Bundled, SyncImports: info.SyncImports, Windows: int32(windows[info.Name]),
		Unusable: info.Unusable, Description: info.Description, DescriptionAuto: info.Generated, HasAvatar: info.HasAvatar,
		Elsewhere: info.Away, Alias: info.Alias, AliasPath: info.AliasPath, Served: info.Served, Unsettled: info.Unsettled,
		UiMeta: info.UI, UiMetaRevisions: info.Revisions, Shared: info.Shared}
}

func (s *service) show(ctx context.Context, name, active string) (*profilev1.Profile, error) {
	info, err := s.profiles.Info(name)
	if err != nil {
		return nil, refusal(err)
	}
	return message(info, active, s.profiles.Windows(server.WindowID(ctx))), nil
}

func (s *service) List(ctx context.Context, _ *profilev1.ListRequest) (*profilev1.ListResponse, error) {
	return s.list(ctx, s.active(ctx), server.WindowID(ctx))
}

// Greeting returns the profiles part key for ServerService.Hello.
func (s *service) Greeting() string { return "profiles" }

// Greet returns visible profiles, active profile, permanent default, and opening profile for a connecting client.
func (s *service) Greet(ctx context.Context, hello server.Hello) (proto.Message, error) {
	active := s.active(ctx)
	if name := strings.TrimSpace(hello.Profile); name != "" {
		if cfg, err := server.Profile(ctx, s.profiles.Config(), name); err == nil {
			active = cfg.Profile()
		} else {
			active = name
		}
	}
	listed, err := s.list(ctx, active, cmp.Or(hello.Window, server.WindowID(ctx)))
	if err != nil {
		return nil, err
	}
	return listed, nil
}

func (s *service) list(ctx context.Context, active, window string) (*profilev1.ListResponse, error) {
	infos, err := s.profiles.Infos()
	if err != nil {
		return nil, err
	}
	windows := s.profiles.Windows(window)
	opening := profile.Default
	response := &profilev1.ListResponse{Active: active, InstallId: install.ID(), DefaultProfile: profile.Default}
	// An isolated server lists only its startup profile.
	scope := s.profiles.Scope()
	for _, info := range infos {
		// Profile-scoped tickets see only their granted profile.
		if (scope == "" || info.Name == scope) && server.Reaches(ctx, info.Name) {
			if info.Sticky {
				opening = info.Name
			}
			response.Profiles = append(response.Profiles, message(info, active, windows))
		}
	}
	response.OpeningProfile = opening
	// Include deleted profiles with unfinished cleanup so clients can offer Settle.
	gone := s.profiles.Gone()
	for _, name := range slices.Sorted(maps.Keys(gone)) {
		if (scope == "" || name == scope) && server.Reaches(ctx, name) {
			response.Unfinished = append(response.Unfinished, &profilev1.Unfinished{Name: name, Unsettled: gone[name]})
		}
	}
	return response, nil
}

func (s *service) Show(ctx context.Context, request *profilev1.ShowRequest) (*profilev1.ShowResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	shown, err := s.show(ctx, s.named(ctx, request.GetName()), s.active(ctx))
	if err != nil {
		return nil, err
	}
	return &profilev1.ShowResponse{Profile: shown}, nil
}

func (s *service) Create(ctx context.Context, request *profilev1.CreateRequest) (*profilev1.CreateResponse, error) {
	// Creating is a host operation, but cloning reads the source profile, which a creation grant must reach.
	if err := reach(ctx, request.GetFrom()); err != nil {
		return nil, err
	}
	// New profiles or clones without an explicit source default to the requesting window's active profile.
	active := s.active(ctx)
	made, err := s.profiles.Create(profile.Request{Name: request.GetName(), Clone: request.GetClone(), From: request.GetFrom(), All: request.GetAll(),
		Channels: request.GetChannels(), SyncImports: request.GetSyncImports(), NoSkills: request.GetNoSkills(),
		Soul: request.GetSoul(), NoCredentials: request.GetNoCredentials(), Isolated: request.GetIsolated(), Model: request.GetModel(),
		Provider: request.GetProvider(), Launch: active, Description: request.GetDescription()})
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

// Delete removes a profile, moving any other open terminals on it to the default profile once confirmed.
func (s *service) Delete(ctx context.Context, request *profilev1.DeleteRequest) (*profilev1.DeleteResponse, error) {
	// A registry grant deletes exactly the profile it was minted for.
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	done, err := s.profiles.Delete(request.GetName(), profile.Asking{Window: server.WindowID(ctx), Others: request.GetOthers()})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.DeleteResponse{Path: done.Path, Done: done.Done, Failed: done.Failed, Failure: done.Failure, Windows: int32(done.Windows)}, nil
}

// Switch verifies that the target profile is usable and returns its status without mutating server state.
func (s *service) Switch(ctx context.Context, request *profilev1.SwitchRequest) (*profilev1.SwitchResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	if err := s.profiles.Check(request.GetName()); err != nil {
		return nil, refusal(err)
	}
	canon, _ := profile.Canon(request.GetName())
	shown, err := s.show(ctx, canon, canon)
	if err != nil {
		return nil, err
	}
	return &profilev1.SwitchResponse{Profile: shown}, nil
}

// SetOpening sets the default startup profile, or resets to the default profile if empty.
func (s *service) SetOpening(ctx context.Context, request *profilev1.SetOpeningRequest) (*profilev1.SetOpeningResponse, error) {
	name := strings.TrimSpace(request.GetName())
	if name == "" {
		name = profile.Default
	}
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	if err := s.profiles.SetOpening(name); err != nil {
		return nil, refusal(err)
	}
	shown, err := s.show(ctx, name, s.active(ctx))
	if err != nil {
		return nil, err
	}
	return &profilev1.SetOpeningResponse{Profile: shown}, nil
}

// Rename renames a profile and updates other open terminals on it once confirmed.
func (s *service) Rename(ctx context.Context, request *profilev1.RenameRequest) (*profilev1.RenameResponse, error) {
	// The profile renamed must be the grant's; the new name is a new profile.
	if err := reach(ctx, request.GetOld()); err != nil {
		return nil, err
	}
	done, err := s.profiles.Rename(request.GetOld(), request.GetNew(), profile.Asking{Window: server.WindowID(ctx), Others: request.GetOthers()})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.RenameResponse{Path: done.Path, Name: done.Name, Done: done.Done, Failed: done.Failed, Windows: int32(done.Windows)}, nil
}

// Attend tracks an open window on its profile and streams rename or deletion events until the stream closes.
func (s *service) Attend(ctx context.Context, request *profilev1.AttendRequest, stream profilev1connect.ProfileServiceAttendServerStream) error {
	attendance, err := s.profiles.Attend(server.WindowID(ctx), s.named(ctx, request.GetProfile()))
	if err != nil {
		return refusal(err)
	}
	defer attendance.Close()
	defer s.host.Windows.Attend(server.WindowID(ctx), server.Own(ctx))()
	// Signal to the client that window attendance is now active.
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
				told.Fallback = profile.Default
			}
			if err := stream.Send(told); err != nil {
				return err
			}
		}
	}
}

func (s *service) Export(ctx context.Context, request *profilev1.ExportRequest) (*profilev1.ExportResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	data, file, err := s.profiles.Export(name)
	if err != nil {
		return nil, refusal(err)
	}
	canon, _ := profile.Canon(name)
	return &profilev1.ExportResponse{Archive: data, FileName: file, Name: canon}, nil
}

func (s *service) Import(ctx context.Context, request *profilev1.ImportRequest) (*profilev1.ImportResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	dir, err := s.profiles.Import(ctx, request.GetArchive(), request.GetName(), func(target string) error {
		return reach(ctx, target)
	})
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
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "icebath_dist_preview_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	found, err := s.profiles.Plan(ctx, request.GetSource(), work, request.GetName(), func(target string) error {
		return reach(ctx, target)
	})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.PlanResponse{Plan: plan(found)}, nil
}

func (s *service) Install(ctx context.Context, request *profilev1.InstallRequest) (*profilev1.InstallResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	done, err := s.profiles.Install(ctx, request.GetSource(), request.GetName(), request.GetForce(), func(target string) error {
		return reach(ctx, target)
	})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.InstallResponse{Plan: plan(done)}, nil
}

func (s *service) Update(ctx context.Context, request *profilev1.UpdateRequest) (*profilev1.UpdateResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	done, err := s.profiles.Update(ctx, s.named(ctx, request.GetName()), request.GetForceConfig())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.UpdateResponse{Plan: plan(done)}, nil
}

func (s *service) Info(ctx context.Context, request *profilev1.InfoRequest) (*profilev1.InfoResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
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
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	note, err := s.profiles.SetBundled(s.named(ctx, request.GetName()), request.GetOn())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.BundledResponse{Note: note}, nil
}

// SyncImports enables or disables syncing imported skills and prompts with other profiles.
func (s *service) SyncImports(ctx context.Context, request *profilev1.SyncImportsRequest) (*profilev1.SyncImportsResponse, error) {
	if err := reach(ctx, request.GetName()); err != nil {
		return nil, err
	}
	note, err := s.profiles.SetSyncImports(s.named(ctx, request.GetName()), s.active(ctx), request.GetOn())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.SyncImportsResponse{Note: note}, nil
}
