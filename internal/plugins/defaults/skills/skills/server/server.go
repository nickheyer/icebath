package server

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	skills *skills.Registry
	taken  skills.TakenIn
	// Skills hub client for registries, security scanning, and installs
	hub *hub.Hub
	// Verb layer the slash commands share for showing, toggling, trusting and bundles
	verbs *Verbs
	// Connected client windows for request capability checks
	windows *server.Windows
	// Active secret prompt streams keyed by window ID for capability downgrade teardown
	secretsMu     sync.Mutex
	secretStreams map[string]map[*secretStream]struct{}
	// Answers of the requests that carried a request ID, kept per RPC so a request sent again gets its first answer
	bundleSaves   server.Receipts[*skillsv1.SaveBundleResponse]
	bundleDeletes server.Receipts[*skillsv1.DeleteBundleResponse]
	uninstalls    server.Receipts[*skillsv1.UninstallResponse]
	answers       server.Receipts[*skillsv1.AnswerResponse]
	secretAnswers server.Receipts[*skillsv1.AnswerSecretResponse]
}

// scoped names whose request a request ID belongs to and what the request acts on: the profile and the objects it names.
func scoped(profile string, names ...string) string {
	return strings.Join(append([]string{profile}, names...), "\x00")
}

// detached returns the context the work of a request runs under: when the request carries a request ID, one the caller's leaving does
// not end, so the first request finishes what it started and a repeat reads its answer, and ctx itself when it carries none.
func detached(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func Register(registry *server.Registry, cfg *config.Config, skillset *skills.Registry, taken skills.TakenIn, verbs *Verbs,
	windows *server.Windows) {
	registry.Register(&service{config: cfg, skills: skillset, taken: taken, hub: verbs.hub, verbs: verbs, windows: windows})
}

func (s *service) Mount(services *connect.Server) {
	skillsv1connect.RegisterSkillsServiceHandler(services, s)
}

// Guards keeps to the user what can change a locked skill (resetting, repairing, updating, removing and importing skills) and what
// brings in skills or trust from outside (installing a staged skill, trusting a source, adding a tap). Turning skills on and off writes
// the settings Manages names, so it needs what writing them through ConfigService.Set needs.
func (s *service) Guards() map[string]string {
	return map[string]string{
		skillsv1connect.SkillsServiceResetProcedure:     server.CanLock,
		skillsv1connect.SkillsServiceRepairProcedure:    server.CanLock,
		skillsv1connect.SkillsServiceUpdateProcedure:    server.CanLock,
		skillsv1connect.SkillsServiceUninstallProcedure: server.CanLock,
		skillsv1connect.SkillsServiceImportProcedure:    server.CanLock,
		skillsv1connect.SkillsServiceCommitProcedure:    server.CanLower,
		skillsv1connect.SkillsServiceTrustProcedure:     server.CanLower,
		skillsv1connect.SkillsServiceTapProcedure:       server.CanLower,
		skillsv1connect.SkillsServiceToggleProcedure:    server.CanLower,
	}
}

// profile resolves the profile a request's scope names. The transport checks a profile-scoped ticket against a request's top-level
// profile only, and this one sits inside the scope message, so the resolved profile is checked against the ticket here.
func (s *service) profile(ctx context.Context, scope *skillsv1.Scope) (*config.Config, error) {
	cfg, err := server.Profile(ctx, s.config, scope.GetProfile())
	if err != nil {
		return nil, err
	}
	if grant, ok := server.Granted(ctx); ok && !grant.Reaches(cfg.Profile()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+grant.Profile+", not "+
			cfg.Profile()+".")
	}
	return cfg, nil
}

// Resolves the request's profile scope and ensures built-in skills are synced.
func (s *service) scope(ctx context.Context, scope *skillsv1.Scope) (*skills.Scope, error) {
	cfg, err := s.profile(ctx, scope)
	if err != nil {
		return nil, err
	}
	out := s.skills.Scope(cfg, scope.GetDirectory())
	return out, out.Seed(ctx)
}

// coded gives an error from Verbs the code the service answers with: NOT_FOUND for something missing, ALREADY_EXISTS for a bundle name
// in use, INVALID_ARGUMENT for a bundle that cannot be made, and fallback for anything else.
func coded(err error, fallback connect.Code) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return server.Refuse(connect.CodeNotFound, err)
	case errors.Is(err, fs.ErrExist):
		return server.Refuse(connect.CodeAlreadyExists, err)
	case errors.Is(err, fs.ErrInvalid):
		return server.Refuse(connect.CodeInvalidArgument, err)
	}
	return server.Refuse(fallback, err)
}

func (s *service) List(ctx context.Context, request *skillsv1.ListRequest) (*skillsv1.ListResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	return s.verbs.List(scope, request.GetSurface(), s.taken(scope.Config))
}

func (s *service) Show(ctx context.Context, request *skillsv1.ShowRequest) (*skillsv1.ShowResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	response, err := s.verbs.Show(ctx, scope, request.GetName(), request.GetSurface(), s.taken(scope.Config))
	if err != nil {
		return nil, coded(err, connect.CodeInternal)
	}
	return response, nil
}

func (s *service) Toggle(ctx context.Context, request *skillsv1.ToggleRequest) (*skillsv1.ToggleResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	response, err := s.verbs.Toggle(scope, request.GetNames(), request.GetEnabled(), request.GetSurface())
	if err != nil {
		return nil, coded(err, connect.CodeFailedPrecondition)
	}
	return response, nil
}

func (s *service) Trust(ctx context.Context, request *skillsv1.TrustRequest) (*skillsv1.TrustResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	return s.verbs.Trust(scope, request.GetPath(), request.GetUntrust()), nil
}

func synced(result *skills.Synced) *skillsv1.Synced {
	if result == nil {
		return nil
	}
	return &skillsv1.Synced{
		Copied: result.Copied, Updated: result.Updated, Skipped: int32(result.Skipped), Modified: result.Modified, Cleaned: result.Cleaned,
		Suppressed: result.Suppressed, Relocated: result.Relocated, Deferred: result.Deferred, Backfilled: result.Backfilled,
		Total: int32(result.Total), OptedOut: result.OptedOut, Problems: result.Problems,
	}
}

// Formats a summary of copied and updated built-in skills.
func did(result *skills.Synced) string {
	copied, updated := len(result.Copied), len(result.Updated)
	switch {
	case copied > 0 && updated > 0:
		return "Copied " + strs.Count(copied, "built-in skill") + " and updated " + strs.Count(updated, "other") + "."
	case copied > 0:
		return "Copied " + strs.Count(copied, "built-in skill") + "."
	case updated > 0:
		return "Updated " + strs.Count(updated, "built-in skill") + "."
	}
	return "All built-in skills are already present."
}

func (s *service) Reset(ctx context.Context, request *skillsv1.ResetRequest) (*skillsv1.ResetResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	message, result, err := scope.Reset(ctx, request.GetName(), request.GetRestore())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &skillsv1.ResetResponse{Message: message, Synced: synced(result)}, nil
}

func (s *service) Modified(ctx context.Context, request *skillsv1.ModifiedRequest) (*skillsv1.ModifiedResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	names, err := scope.Modified()
	if err != nil {
		return nil, err
	}
	return &skillsv1.ModifiedResponse{Names: names}, nil
}

func (s *service) Diff(ctx context.Context, request *skillsv1.DiffRequest) (*skillsv1.DiffResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	diffs, err := scope.Diff(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	response := &skillsv1.DiffResponse{}
	for _, d := range diffs {
		response.Files = append(response.Files, &skillsv1.FileDiff{Path: d.Path, Status: d.Status, Diff: d.Diff})
	}
	return response, nil
}

func (s *service) OptOut(ctx context.Context, request *skillsv1.OptOutRequest) (*skillsv1.OptOutResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	response := &skillsv1.OptOutResponse{Marker: scope.OptOutMarker()}
	if request.GetOut() && request.GetDry() {
		removed, kept, err := scope.RemovePristine(true)
		if err != nil {
			return nil, err
		}
		response.Removed = removed
		for _, k := range kept {
			response.Kept = append(response.Kept, &skillsv1.KeptSkill{Name: k.Name, Reason: k.Reason})
		}
		return response, nil
	}
	if response.Message, response.Changed, err = scope.OptOut(request.GetOut()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	switch {
	case request.GetOut() && request.GetRemove():
		removed, kept, err := scope.RemovePristine(false)
		if err != nil {
			return nil, err
		}
		response.Removed = removed
		for _, k := range kept {
			response.Kept = append(response.Kept, &skillsv1.KeptSkill{Name: k.Name, Reason: k.Reason})
		}
	case !request.GetOut() && request.GetSync():
		result, err := scope.Sync(ctx)
		if err != nil {
			return nil, err
		}
		said := "Built-in skill syncing is already enabled for this profile."
		if response.GetChanged() {
			said = "Re-enabled built-in skill syncing for this profile."
		}
		response.Synced, response.Message = synced(result), said+" "+did(result)
	}
	return response, nil
}

func (s *service) Repair(ctx context.Context, request *skillsv1.RepairRequest) (*skillsv1.RepairResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	result, err := scope.Repair(request.GetName(), request.GetRestore())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &skillsv1.RepairResponse{Restored: result.Restored, Backfilled: result.Backfilled, BackedUp: result.BackedUp, BackupDir: result.BackupDir}, nil
}

func (s *service) Reload(ctx context.Context, request *skillsv1.ReloadRequest) (*skillsv1.ReloadResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	reloaded, err := scope.Reload(s.taken(scope.Config))
	if err != nil {
		return nil, err
	}
	response := &skillsv1.ReloadResponse{Total: int32(reloaded.Total)}
	for _, c := range reloaded.Added {
		response.Added = append(response.Added, &skillsv1.Command{Name: c.Key, Description: c.Description})
	}
	for _, c := range reloaded.Removed {
		response.Removed = append(response.Removed, &skillsv1.Command{Name: c.Key, Description: c.Description})
	}
	return response, nil
}

func (s *service) Bundles(ctx context.Context, request *skillsv1.BundlesRequest) (*skillsv1.BundlesResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	return s.verbs.Bundles(scope, s.taken(scope.Config))
}

// SaveBundle saves, replaces or renames a bundle in one locked step (Verbs.SaveBundle), once per request ID.
func (s *service) SaveBundle(ctx context.Context, request *skillsv1.SaveBundleRequest) (*skillsv1.SaveBundleResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.bundleSaves.Once(ctx, scoped(scope.Config.Profile(), request.GetName()), id, func() (*skillsv1.SaveBundleResponse, error) {
		saved, err := s.verbs.SaveBundle(detached(ctx, id), scope, skills.Saving{Name: request.GetName(), Skills: request.GetSkills(),
			Description: request.GetDescription(), Instruction: request.GetInstruction(), Overwrite: request.GetOverwrite(),
			From: request.GetRenameFrom()}, s.taken(scope.Config))
		if err != nil {
			return nil, coded(err, connect.CodeInternal)
		}
		return &skillsv1.SaveBundleResponse{Bundle: saved}, nil
	})
}

// DeleteBundle deletes a bundle once per request ID.
func (s *service) DeleteBundle(ctx context.Context, request *skillsv1.DeleteBundleRequest) (*skillsv1.DeleteBundleResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.bundleDeletes.Once(ctx, scoped(scope.Config.Profile(), request.GetName()), id, func() (*skillsv1.DeleteBundleResponse, error) {
		path, err := s.verbs.DeleteBundle(detached(ctx, id), scope, request.GetName())
		if err != nil {
			return nil, coded(err, connect.CodeInternal)
		}
		return &skillsv1.DeleteBundleResponse{Path: path}, nil
	})
}
