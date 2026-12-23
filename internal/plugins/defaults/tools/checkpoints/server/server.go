package server

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1/checkpointsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config   *config.Config
	sessions *sessions.Registry
	terminal *terminal.Terminal
	// Answers of the requests that carried a request ID
	restores     server.Receipts[*checkpointsv1.RestoreResponse]
	prunes       server.Receipts[*checkpointsv1.PruneResponse]
	clears       server.Receipts[*checkpointsv1.ClearResponse]
	legacyClears server.Receipts[*checkpointsv1.ClearLegacyResponse]
}

// Register adds CheckpointService to registry and returns the verbs /checkpoints runs through it.
func Register(registry *server.Registry, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal) *Verbs {
	s := &service{config: cfg, sessions: stores, terminal: host}
	registry.Register(s)
	return &Verbs{service: s}
}

func (s *service) Mount(services *connect.Server) {
	checkpointsv1connect.RegisterCheckpointServiceHandler(services, s)
}

// scope resolves the checkpoint scope for session id, returning NotFound if the session belongs to another profile.
func (s *service) scope(ctx context.Context, name, id string) (*checkpoints.Scope, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	scope, err := Scope(ctx, cfg, s.sessions, s.terminal, id)
	if err != nil {
		return nil, err
	}
	if scope.Profile != cfg.Profile() {
		return nil, connect.NewError(connect.CodeNotFound, "Session "+id+" was not found in profile "+cfg.Profile()+". Check /sessions.")
	}
	return scope, nil
}

// Scope returns the checkpoint scope for session id using its profile and working directory.
func Scope(ctx context.Context, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal, id string) (*checkpoints.Scope, error) {
	if id == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "No session is open, so there are no checkpoints to restore.")
	}
	store, err := stores.Of(cfg)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return checkpoints.For(sessions.Settings(cfg, session), session.GetDirectory(), host), nil
}

func stamp(when time.Time) *timestamppb.Timestamp {
	if when.IsZero() {
		return nil
	}
	return timestamppb.New(when)
}

func (s *service) List(ctx context.Context, request *checkpointsv1.ListRequest) (*checkpointsv1.ListResponse, error) {
	scope, err := s.scope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	response := &checkpointsv1.ListResponse{Enabled: scope.Enabled(), Refusal: scope.Refusal, Directory: scope.Directory, Profile: scope.Profile}
	if !scope.Enabled() {
		return response, nil
	}
	for _, entry := range scope.List(ctx, scope.Directory) {
		response.Checkpoints = append(response.Checkpoints, &checkpointsv1.Checkpoint{Hash: entry.Hash, Short: entry.Short, When: stamp(entry.When),
			Reason: entry.Reason, Files: int32(entry.Files), Insertions: int32(entry.Insertions), Deletions: int32(entry.Deletions)})
	}
	return response, nil
}

// refuse returns a FailedPrecondition error if checkpoints are disabled or unsupported for the session's backend.
func refuse(scope *checkpoints.Scope) error {
	if scope.Refusal != "" {
		return connect.NewError(connect.CodeFailedPrecondition, scope.Refusal)
	}
	if !scope.Enabled() {
		return connect.NewError(connect.CodeFailedPrecondition, checkpoints.NotEnabled)
	}
	return nil
}

// target resolves a checkpoint reference (index or hash prefix) for scope, respecting context cancellation.
func target(ctx context.Context, scope *checkpoints.Scope, reference string) (string, error) {
	if err := refuse(scope); err != nil {
		return "", err
	}
	sha, err := scope.Resolve(ctx, scope.Directory, reference)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return sha, nil
}

func (s *service) Diff(ctx context.Context, request *checkpointsv1.DiffRequest) (*checkpointsv1.DiffResponse, error) {
	scope, err := s.scope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	diff, sha, err := Diff(ctx, scope, request.GetCheckpoint())
	if err != nil {
		return nil, err
	}
	return &checkpointsv1.DiffResponse{Hash: sha, Stat: diff.Stat, Diff: diff.Patch, Lines: tools.DiffLines(diff.Patch)}, nil
}

// Diff returns changes in the session's project since reference, or since the oldest checkpoint when reference is empty.
func Diff(ctx context.Context, scope *checkpoints.Scope, reference string) (*checkpoints.Diff, string, error) {
	if reference == "" {
		if err := refuse(scope); err != nil {
			return nil, "", err
		}
		diff, err := scope.SessionDiffContext(ctx, scope.Directory)
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if err != nil {
			return nil, "", connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return diff, diff.Baseline, nil
	}
	sha, err := target(ctx, scope, reference)
	if err != nil {
		return nil, "", err
	}
	diff, err := scope.Diff(ctx, scope.Directory, sha)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err != nil {
		return nil, "", connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return diff, sha, nil
}

func (s *service) Restore(ctx context.Context, request *checkpointsv1.RestoreRequest) (*checkpointsv1.RestoreResponse, error) {
	scope, err := s.scope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetSessionId()); err != nil {
		return nil, err
	}
	key := scope.Profile + "\x00" + request.GetSessionId()
	return s.restores.Once(ctx, key, request.GetRequestId(), func() (*checkpointsv1.RestoreResponse, error) {
		// Complete the restore even if the RPC request is canceled.
		sha, err := target(context.WithoutCancel(ctx), scope, request.GetCheckpoint())
		if err != nil {
			return nil, err
		}
		restored, err := scope.Restore(scope.Directory, sha, request.GetFile(), request.GetFile() == "" && !request.GetAll())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return Restored(restored), nil
	})
}

// Restored converts a checkpoints.Restored result into a protobuf RestoreResponse.
func Restored(restored *checkpoints.Restored) *checkpointsv1.RestoreResponse {
	return &checkpointsv1.RestoreResponse{RestoredTo: restored.To, Reason: restored.Reason, Directory: restored.Directory, File: restored.File,
		Safe: restored.Safe, Restored: restored.Files, KeptEdits: restored.Edits, KeptOversize: restored.Oversize, FailedDeletes: restored.FailedDeletes,
		Safety: restored.Safety, Deleted: restored.Deleted, Linked: restored.Linked}
}

func (s *service) Status(ctx context.Context, request *checkpointsv1.StatusRequest) (*checkpointsv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	status := checkpoints.Open(cfg).Status(ctx)
	response := &checkpointsv1.StatusResponse{Base: status.Base, Exists: status.Exists, StoreBytes: status.StoreBytes,
		LegacyBytes: status.LegacyBytes, TotalBytes: status.TotalBytes, Footprint: status.Footprint, Profile: cfg.Profile(),
		Projects: projects(status.Projects)}
	for _, archive := range status.Archives {
		response.Archives = append(response.Archives, &checkpointsv1.Archive{Name: archive.Name, Bytes: archive.Bytes, Modified: stamp(archive.Modified)})
	}
	return response, nil
}

// projects converts project statuses into their protobuf form.
func projects(list []checkpoints.ProjectStatus) []*checkpointsv1.Project {
	var out []*checkpointsv1.Project
	for _, project := range list {
		out = append(out, &checkpointsv1.Project{Hash: project.Hash, Workdir: project.Workdir, Exists: project.Exists,
			Created: stamp(project.Created), Touched: stamp(project.Touched), Commits: int32(project.Commits)})
	}
	return out
}

// Prune deletes stale and confirmed orphan projects and fits the store to its size limit, with the profile's retention and limit where
// the request gives none.
func (s *service) Prune(ctx context.Context, request *checkpointsv1.PruneRequest) (*checkpointsv1.PruneResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	days := int32(cfg.GetDuration(checkpointsconfig.Retention) / (24 * time.Hour))
	if request.RetentionDays != nil {
		days = request.GetRetentionDays()
	}
	megabytes := int32(cfg.GetInt(checkpointsconfig.MaxTotalSize))
	if request.MaxSizeMb != nil {
		megabytes = request.GetMaxSizeMb()
	}
	if days < 0 || megabytes < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Retention days and the size limit must be 0 or more.")
	}
	options := checkpoints.PruneOptions{Retention: time.Duration(days) * 24 * time.Hour, MaxTotalMB: int(megabytes), DryRun: request.GetDryRun(),
		Confirmed: map[string]bool{}}
	for _, hash := range request.GetConfirmed() {
		options.Confirmed[hash] = true
	}
	return s.prunes.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*checkpointsv1.PruneResponse, error) {
		pruned, err := checkpoints.Open(cfg).Prune(options)
		if err != nil {
			return nil, err
		}
		return &checkpointsv1.PruneResponse{Scanned: int32(pruned.Scanned), Orphans: int32(pruned.Orphans), Stale: int32(pruned.Stale),
			Errors: int32(pruned.Errors), Freed: pruned.Freed, Missing: projects(pruned.Missing), Deleted: projects(pruned.Deleted),
			RetentionDays: days, MaxSizeMb: megabytes, Over: pruned.Over}, nil
	})
}

func (s *service) Clear(ctx context.Context, request *checkpointsv1.ClearRequest) (*checkpointsv1.ClearResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.clears.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*checkpointsv1.ClearResponse, error) {
		freed, err := checkpoints.Open(cfg).Clear()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "Could not delete the checkpoints: "+err.Error()+".")
		}
		return &checkpointsv1.ClearResponse{Freed: freed}, nil
	})
}

func (s *service) ClearLegacy(ctx context.Context, request *checkpointsv1.ClearLegacyRequest) (*checkpointsv1.ClearLegacyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.legacyClears.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*checkpointsv1.ClearLegacyResponse, error) {
		cleared := checkpoints.Open(cfg).ClearLegacy()
		return &checkpointsv1.ClearLegacyResponse{Deleted: int32(cleared.Deleted), Freed: cleared.Freed, Errors: int32(cleared.Errors)}, nil
	})
}

// Report formats restore results as status lines covering restored and deleted files, the undo safety checkpoint, or why nothing changed.
func Report(restored *checkpointsv1.RestoreResponse) []string {
	to := restored.GetRestoredTo()
	if restored.GetSafety() == "" {
		edits, oversize, failed, linked := restored.GetKeptEdits(), restored.GetKeptOversize(), restored.GetFailedDeletes(), restored.GetLinked()
		switch {
		case len(edits) > 0 && len(oversize) == 0 && len(failed) == 0 && len(linked) == 0:
			return []string{"Nothing was restored because you modified every affected file since checkpoint " + to + ": " + strs.And(edits) + ".",
				"Run /rollback " + to + " --all to restore them anyway."}
		case len(edits) > 0 || len(oversize) > 0 || len(failed) > 0 || len(linked) > 0:
			return append([]string{"Nothing was restored from checkpoint " + to + ", so no file changed."}, kept(restored)...)
		}
		return []string{"Nothing was restored because your files already match checkpoint " + to + "."}
	}
	target := "your files"
	if restored.GetFile() != "" {
		target = filepath.ToSlash(restored.GetFile())
	}
	head := "✓ Restored " + target + " to checkpoint " + to
	if reason := strings.TrimSpace(restored.GetReason()); reason != "" {
		head += ", “" + reason + "”"
	}
	lines := []string{head + ".", undo(restored)}
	if deleted := restored.GetDeleted(); len(deleted) > 0 {
		lines = append(lines, "Removed "+strs.AndMore(deleted, 10)+" (not in the checkpoint).")
	}
	return append(lines, kept(restored)...)
}

// undo formats the undo hint naming the pre-rollback safety checkpoint and rollback command (--all for whole-project restores so
// rollback writes are not skipped as user edits, or the explicit path for single-file/folder restores).
func undo(restored *checkpointsv1.RestoreResponse) string {
	safety := restored.GetSafety()
	command := "/rollback " + safety + " --all"
	if file := restored.GetFile(); file != "" {
		command = "/rollback " + safety + " " + filepath.ToSlash(file)
	}
	return "Checkpoint " + safety + " saved your files before this rollback. Run " + command + " to undo it."
}

// kept formats status lines explaining which paths were skipped or left unchanged during a restore.
func kept(restored *checkpointsv1.RestoreResponse) []string {
	var lines []string
	if edits := restored.GetKeptEdits(); len(edits) > 0 {
		lines = append(lines, "Kept your edits to "+strs.And(edits)+".", "Run /rollback "+restored.GetRestoredTo()+" --all to restore those files too.")
	}
	if oversize := restored.GetKeptOversize(); len(oversize) > 0 {
		lines = append(lines, "Kept "+strs.And(oversize)+" unchanged because they exceed the checkpoint size limit or were too large or unreadable "+
			"when the checkpoint was saved.")
	}
	if failed := restored.GetFailedDeletes(); len(failed) > 0 {
		lines = append(lines, "⚠ Could not delete "+strs.And(failed)+", so they are still there.")
	}
	if linked := restored.GetLinked(); len(linked) > 0 {
		lines = append(lines, "Skipped "+strs.AndMore(linked, 10)+" because a symlink, junction, or mount point sits at or above them, "+
			"so restoring would modify external files.")
	}
	return lines
}
