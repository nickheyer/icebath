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

	"github.com/lotekrelay/icebath/v2/internal/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills/snapshots"
	curatorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// done returns the total number of skill changes made by the run.
func (r Run) done() int {
	return len(r.Stale) + len(r.Revived) + len(r.Archived) + len(r.Deleted) + len(r.Merges) + len(r.Created) + len(r.Changed)
}

// before captures a pre-run skill snapshot when backup is enabled; returns false if snapshot creation failed.
func (c *Curator) before(cfg *config.Config, scope *skills.Scope, run *Run, emit func(Event)) bool {
	if run.Preview || !cfg.GetBool(curatorconfig.BackupEnabled) {
		return true
	}
	snap, err := scope.Snapshot("Pre-run curator snapshot", run.ID)
	switch {
	case errors.Is(err, snapshots.ErrNoTree):
		return true
	case err != nil:
		run.Failure = "Failed to capture a skill snapshot before running, so no changes were made. " + strs.Sentence(err.Error())
		return false
	}
	run.Snapshot = snap.ID
	emit(Event{Line: "Created skill snapshot " + snap.ID + "."})
	return true
}

// settle removes the run's snapshot if no changes occurred and prunes old snapshots beyond retention limits, keeping failed partial runs.
func (c *Curator) settle(cfg *config.Config, scope *skills.Scope, run *Run) {
	if run.Preview {
		return
	}
	store := scope.Snapshots()
	if run.Snapshot != "" && run.done() == 0 {
		if err := store.Remove(run.Snapshot); err != nil && !errors.Is(err, snapshots.ErrGone) {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: failed to remove unused snapshot")
		}
		run.Snapshot = ""
	}
	prune(cfg, store, run.Snapshot)
}

// prune removes snapshots exceeding retention limits while protecting the specified snapshot ID.
func prune(cfg *config.Config, store snapshots.Store, protect string) {
	if _, err := store.Prune(cfg.GetInt(curatorconfig.BackupKeep), cfg.GetDuration(curatorconfig.BackupAge), time.Now(),
		map[string]bool{protect: protect != ""}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: failed to prune skill snapshots")
	}
}

// Snapshots returns the profile's skill snapshots, newest first.
func (c *Curator) Snapshots(cfg *config.Config) ([]snapshots.Snapshot, error) {
	return c.scope(cfg).Snapshots().List()
}

// Backup takes a manual skill snapshot under the run lock and prunes old snapshots.
func (c *Curator) Backup(cfg *config.Config, reason string) (string, error) {
	release, err := c.hold(cfg)
	if err != nil {
		return "", err
	}
	defer release()
	scope := c.scope(cfg)
	snap, err := scope.Snapshot(cmp.Or(strings.TrimSpace(reason), "Manual snapshot"), "")
	if err != nil {
		return "", err
	}
	prune(cfg, scope.Snapshots(), snap.ID)
	return "Created snapshot " + snap.ID + " covering " + strs.Count(snap.SkillFiles, "skill") + ".", nil
}

// Rollback restores all skills or a single skill folder from a snapshot under the run lock, then prunes excess snapshots.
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

// snapshotOf converts a snapshot to its protobuf representation.
func snapshotOf(snap snapshots.Snapshot) *curatorv1.Snapshot {
	return &curatorv1.Snapshot{Id: snap.ID, Reason: snap.Reason, Created: stamp(snap.Created), Bytes: snap.Bytes,
		SkillFiles: int32(snap.SkillFiles), Run: snap.Run}
}

// unkept maps a snapshot error to a Connect error.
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

// Compare compares the snapshot id against the next newer snapshot, or against the current skill tree when it is the newest, for
// SnapshotDiff and /curator compare alike. Its errors come from the snapshot store, such as snapshots.ErrGone.
func (c *Curator) Compare(cfg *config.Config, id string) (*curatorv1.SnapshotDiffResponse, error) {
	scope := c.scope(cfg)
	store := scope.Snapshots()
	snap, err := store.Get(id)
	if err != nil {
		return nil, err
	}
	before, err := snapshots.Files(snap)
	if err != nil {
		return nil, err
	}
	out := &curatorv1.SnapshotDiffResponse{}
	listed, err := store.List()
	if err != nil {
		return nil, err
	}
	var after map[string][]byte
	// List is newest first, so index at-1 is the next newer snapshot.
	if at := slices.IndexFunc(listed, func(other snapshots.Snapshot) bool { return other.ID == snap.ID }); at > 0 {
		out.Against = listed[at-1].ID
		after, err = snapshots.Files(listed[at-1])
	} else {
		after, err = snapshots.TreeFiles(scope.Dir())
	}
	if err != nil {
		return nil, err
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

// Drop deletes the snapshot id for RemoveSnapshot and /curator drop alike, and returns the sentence that reports it.
func (c *Curator) Drop(cfg *config.Config, id string) (string, error) {
	if err := c.scope(cfg).Snapshots().Remove(id); err != nil {
		return "", err
	}
	return "Removed snapshot " + id + ".", nil
}

// SnapshotDiff compares a snapshot against the next newer snapshot or the current skill tree.
func (s *service) SnapshotDiff(ctx context.Context, request *curatorv1.SnapshotRequest) (*curatorv1.SnapshotDiffResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out, err := s.curator.Compare(cfg, request.GetId())
	if err != nil {
		return nil, unkept(err)
	}
	return out, nil
}

// skillFolder returns the nearest ancestor folder containing SKILL.md, or empty if none.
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
	folder := strings.TrimSpace(request.GetFolder())
	scope := cfg.Profile() + "\x00" + request.GetId() + "\x00" + folder
	return s.rolled.Once(ctx, scope, request.GetRequestId(), func() (*curatorv1.ChangeResponse, error) {
		// The restore goes on when its caller goes away, so the same request sent again reads its answer instead of restoring again.
		said, err := s.curator.Rollback(context.WithoutCancel(ctx), cfg, request.GetId(), folder)
		if errors.Is(err, ErrRunning) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, ErrRunning.Error()+" Restore skills after it finishes.")
		}
		if err != nil {
			return nil, unkept(err)
		}
		return &curatorv1.ChangeResponse{Message: said}, nil
	})
}

func (s *service) TakeSnapshot(ctx context.Context, request *curatorv1.TakeSnapshotRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.taken.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*curatorv1.ChangeResponse, error) {
		said, err := s.curator.Backup(cfg, request.GetReason())
		if errors.Is(err, ErrRunning) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, ErrRunning.Error()+" Take the snapshot after it finishes.")
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Failed to take snapshot. "+strs.Full(err.Error()))
		}
		return &curatorv1.ChangeResponse{Message: said}, nil
	})
}

func (s *service) RemoveSnapshot(ctx context.Context, request *curatorv1.RemoveSnapshotRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.dropped.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*curatorv1.ChangeResponse, error) {
		said, err := s.curator.Drop(cfg, request.GetId())
		if err != nil {
			return nil, unkept(err)
		}
		return &curatorv1.ChangeResponse{Message: said}, nil
	})
}
