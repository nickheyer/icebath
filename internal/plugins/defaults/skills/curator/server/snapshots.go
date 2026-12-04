package server

import (
	"cmp"
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/skills/snapshots"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How many changes a run made to the skills
func (r Run) done() int {
	return len(r.Stale) + len(r.Revived) + len(r.Archived) + len(r.Deleted) + len(r.Merges) + len(r.Created) + len(r.Changed)
}

// Takes the snapshot of the skills a run that may change them takes first, while the profile backs them up first: false when it could not
// be taken, the run then changing nothing, its failure said
func (c *Curator) before(cfg *config.Config, scope *skills.Scope, run *Run, emit func(Event)) bool {
	if run.Preview || !cfg.GetBool(curatorconfig.BackupEnabled) {
		return true
	}
	snap, err := scope.Snapshot("Before a run of the curator", run.ID)
	switch {
	case errors.Is(err, snapshots.ErrNoTree):
		return true
	case err != nil:
		run.Failure = "A snapshot of the skills could not be taken first, so the curator changed nothing. " + strs.Sentence(err.Error())
		return false
	}
	run.Snapshot = snap.ID
	emit(Event{Line: "Took a snapshot of the skills first, " + snap.ID + "."})
	return true
}

// Once a run is over: its snapshot goes when it changed nothing, as there is nothing to see or take back, and the snapshots past what the
// profile keeps go, whether or not the profile backs its skills up now. A run that failed half way keeps its snapshot, which puts back what
// it did
func (c *Curator) settle(cfg *config.Config, scope *skills.Scope, run *Run) {
	if run.Preview {
		return
	}
	store := scope.Snapshots()
	if run.Snapshot != "" && run.done() == 0 {
		if err := store.Remove(run.Snapshot); err != nil && !errors.Is(err, snapshots.ErrGone) {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: the snapshot of a run that changed nothing could not be removed")
		}
		run.Snapshot = ""
	}
	prune(cfg, store, run.Snapshot)
}

// Removes the snapshots past what the profile keeps, the one named kept whatever its age
func prune(cfg *config.Config, store snapshots.Store, protect string) {
	if _, err := store.Prune(cfg.GetInt(curatorconfig.BackupKeep), cfg.GetDuration(curatorconfig.BackupAge), time.Now(),
		map[string]bool{protect: protect != ""}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: the snapshots of the skills could not be pruned")
	}
}

// The snapshots of the profile's skills, newest first
func (c *Curator) Snapshots(cfg *config.Config) ([]snapshots.Snapshot, error) {
	return c.scope(cfg).Snapshots().List()
}

// Takes a snapshot of the profile's skills by hand for the reason, with the run lock held so no run changes them meanwhile, and removes
// those past what the profile keeps: what was done, as a sentence a user reads
func (c *Curator) Backup(cfg *config.Config, reason string) (string, error) {
	release, err := c.hold(cfg)
	if err != nil {
		return "", err
	}
	defer release()
	scope := c.scope(cfg)
	snap, err := scope.Snapshot(cmp.Or(strings.TrimSpace(reason), "Taken by hand"), "")
	if err != nil {
		return "", err
	}
	prune(cfg, scope.Snapshots(), snap.ID)
	return "Took the snapshot " + snap.ID + " of " + strs.Count(snap.SkillFiles, "skill") + ".", nil
}

// Puts the skills of the profile back as the snapshot of the id holds them, or the one skill of the folder, with the run lock held so no run
// starts meanwhile, then removes the snapshots past what the profile keeps, the one put back kept: what was done, as a sentence
func (c *Curator) Rollback(ctx context.Context, cfg *config.Config, id, folder string) (string, error) {
	release, err := c.hold(cfg)
	if err != nil {
		return "", err
	}
	defer release()
	scope := c.scope(cfg)
	said, err := scope.RestoreSnapshot(skills.As(ctx, skills.ActorUser), id, folder)
	if err != nil {
		return "", err
	}
	prune(cfg, scope.Snapshots(), id)
	return said, nil
}

// A snapshot as the service answers it
func snapshotOf(snap snapshots.Snapshot) *curatorv1.Snapshot {
	return &curatorv1.Snapshot{Id: snap.ID, Reason: snap.Reason, Created: stamp(snap.Created), Bytes: snap.Bytes,
		SkillFiles: int32(snap.SkillFiles), Run: snap.Run}
}

// Error of a snapshot the user asked about, not found for one no longer kept
func unkept(err error) error {
	if errors.Is(err, snapshots.ErrGone) || errors.Is(err, snapshots.ErrNoFolder) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Snapshots(ctx context.Context, request *curatorv1.SnapshotsRequest) (*curatorv1.SnapshotsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, err := s.curator.scope(cfg).Snapshots().List()
	if err != nil {
		return nil, unkept(err)
	}
	out := &curatorv1.SnapshotsResponse{Enabled: cfg.GetBool(curatorconfig.BackupEnabled), Keep: int32(cfg.GetInt(curatorconfig.BackupKeep))}
	for _, snap := range listed {
		out.Snapshots = append(out.Snapshots, snapshotOf(snap))
	}
	return out, nil
}

// What a run changed: the files of its snapshot against those of the snapshot taken after it, otherwise against the skills as they are now,
// with the folders of the skills that changed
func (s *service) SnapshotDiff(ctx context.Context, request *curatorv1.SnapshotRequest) (*curatorv1.SnapshotDiffResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := s.curator.scope(cfg)
	store := scope.Snapshots()
	snap, err := store.Get(request.GetId())
	if err != nil {
		return nil, unkept(err)
	}
	before, err := snapshots.Files(snap)
	if err != nil {
		return nil, unkept(err)
	}
	out := &curatorv1.SnapshotDiffResponse{}
	listed, err := store.List()
	if err != nil {
		return nil, unkept(err)
	}
	var after map[string][]byte
	// The list is newest first, so the snapshot taken after this one stands just before it
	if at := slices.IndexFunc(listed, func(other snapshots.Snapshot) bool { return other.ID == snap.ID }); at > 0 {
		out.Against = listed[at-1].ID
		after, err = snapshots.Files(listed[at-1])
	} else {
		after, err = snapshots.TreeFiles(scope.Dir())
	}
	if err != nil {
		return nil, unkept(err)
	}
	var folders []string
	for _, change := range snapshots.Compare(before, after) {
		out.Changes = append(out.Changes, &curatorv1.FileChange{Path: change.Path, Kind: change.Kind, Diff: change.Diff})
		if folder := skillFolder(change.Path, before, after); folder != "" && !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	slices.Sort(folders)
	out.Skills = folders
	return out, nil
}

// Folder of the skill a changed file belongs to: the nearest folder above it holding a SKILL.md in either copy. Empty for a file of none
func skillFolder(file string, copies ...map[string][]byte) string {
	for dir := path.Dir(file); dir != "." && dir != "/"; dir = path.Dir(dir) {
		for _, files := range copies {
			if _, ok := files[dir+"/SKILL.md"]; ok {
				return dir
			}
		}
	}
	return ""
}

func (s *service) RestoreSnapshot(ctx context.Context, request *curatorv1.RestoreSnapshotRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.curator.Rollback(ctx, cfg, request.GetId(), strings.TrimSpace(request.GetFolder()))
	if errors.Is(err, ErrRunning) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrRunning.Error()+" Put the skills back once it ends.")
	}
	if err != nil {
		return nil, unkept(err)
	}
	return &curatorv1.ChangeResponse{Message: said}, nil
}

func (s *service) TakeSnapshot(ctx context.Context, request *curatorv1.TakeSnapshotRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.curator.Backup(cfg, request.GetReason())
	if errors.Is(err, ErrRunning) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrRunning.Error()+" Take the snapshot once it ends.")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The snapshot could not be taken. "+strs.Full(err.Error()))
	}
	return &curatorv1.ChangeResponse{Message: said}, nil
}

func (s *service) RemoveSnapshot(ctx context.Context, request *curatorv1.SnapshotRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.curator.scope(cfg).Snapshots().Remove(request.GetId()); err != nil {
		return nil, unkept(err)
	}
	return &curatorv1.ChangeResponse{Message: "The snapshot " + request.GetId() + " is removed."}, nil
}
