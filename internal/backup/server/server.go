package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
)

type service struct {
	config *config.Config
	backup *backup.Backup
}

// Register registers the backup service and returns the slash command verb handler.
func Register(host *server.Server, cfg *config.Config, bk *backup.Backup) *Verbs {
	host.Register(&service{config: cfg, backup: bk})
	return &Verbs{config: cfg, backup: bk}
}

func (s *service) Mount(services *connect.Server) {
	backupv1connect.RegisterBackupServiceHandler(services, s)
}

// Guards keeps restoring to the user: a restore writes back every setting, allowlist and key an archive or snapshot holds, which can
// turn on what has since been turned off, writes ConfigService.Set admits only with CanLower.
func (s *service) Guards() map[string]string {
	return map[string]string{backupv1connect.BackupServiceRestoreProcedure: server.CanLower}
}

// Scoped is the refusal for a connection held to one profile (server.Scoped). Archives and snapshots hold every profile on this
// server, and the profiles a request names are no field the server confines, so such a connection could otherwise restore another
// profile's data into its own, write it to a file of its choosing, or learn every profile's name.
const Scoped = "Backups and snapshots hold every profile on this server, so a connection held to one profile cannot use them."

// scope refuses a connection held to one profile (Scoped).
func scope(ctx context.Context) error {
	if _, scoped := server.Scoped(ctx); scoped {
		return connect.NewError(connect.CodePermissionDenied, Scoped)
	}
	return nil
}

// signer converts a backup Signer enum to its API string label.
func signer(s backup.Signer) string {
	switch s {
	case backup.Own:
		return "own"
	case backup.Trusted:
		return "trusted"
	case backup.Stranger:
		return "other"
	case backup.Forged:
		return "forged"
	}
	return "unsigned"
}

// archive converts a backup Archive to its protobuf representation.
func archive(a backup.Archive) *backupv1.Archive {
	out := &backupv1.Archive{Path: a.Path, Name: a.Name(), Size: a.Size, Made: timestamppb.New(a.Modified), Reason: a.Reason(),
		Signer: signer(a.Signer), Problem: a.Problem}
	if m := a.Manifest; m != nil {
		out.Profiles, out.Shared, out.Secrets, out.Files, out.Bytes = m.Profiles, m.Shared, m.Secrets, int32(len(m.Members)), m.Bytes()
		out.Failed, out.Left, out.Version, out.Host, out.Key = m.Failed, m.Left, m.Version, m.Host, m.Key
	}
	return out
}

// snapshot converts a backup Snapshot to its protobuf representation.
func snapshot(s backup.Snapshot) *backupv1.Snapshot {
	out := &backupv1.Snapshot{Id: s.ID, Label: s.Label(), Signer: signer(s.Signer), Problem: s.Problem}
	if m := s.Manifest; m != nil {
		out.Made, out.Reason, out.Files, out.Bytes = timestamppb.New(m.Made), m.Reason, int32(len(m.Members)), m.Bytes()
		out.Failed, out.Skipped, out.Profiles, out.Shared = m.Failed, m.Skipped, m.Profiles, m.Shared
	}
	return out
}

func (s *service) Archives(ctx context.Context, _ *backupv1.ArchivesRequest) (*backupv1.ArchivesResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	archives, err := s.backup.Archives()
	if err != nil {
		return nil, err
	}
	response := &backupv1.ArchivesResponse{Folder: s.backup.Folder(), Schedule: s.config.GetString(backupconfig.Schedule),
		Key: s.backup.PublicKey()}
	for _, a := range archives {
		response.Archives = append(response.Archives, archive(a))
	}
	if next, ok := s.backup.Next(); ok {
		response.Next = timestamppb.New(next)
	}
	if last, ok := s.backup.Last(); ok {
		response.Last = &backupv1.Last{At: timestamppb.New(last.At), What: last.What, Taken: last.Taken, Failure: last.Failure}
	}
	return response, nil
}

// sender streams task progress events until the caller disconnects.
type sender struct {
	mu   sync.Mutex
	ctx  context.Context
	send func(*backupv1.Event) error
}

func (s *sender) event(event *backupv1.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() == nil {
		s.send(event)
	}
}

// progress emits line and progress percentage events.
func (s *sender) progress(line string, done, total int) {
	if line != "" {
		s.event(&backupv1.Event{Kind: &backupv1.Event_Line{Line: line}})
	}
	if done >= 0 && total >= 0 {
		s.event(&backupv1.Event{Kind: &backupv1.Event_Progress{Progress: &backupv1.Progress{Done: int32(done), Total: int32(total)}}})
	}
}

func (s *sender) done(done *backupv1.Done) {
	s.event(&backupv1.Event{Kind: &backupv1.Event_Done{Done: done}})
}

func (s *service) Create(ctx context.Context, request *backupv1.CreateRequest, out backupv1connect.BackupServiceCreateServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	events := &sender{ctx: ctx, send: out.Send}
	made, err := s.backup.Create(ctx, backup.Ask{Profiles: request.GetProfiles(), Alone: request.GetAlone(), Bare: request.GetBare(),
		Output: request.GetOutput()}, events.progress)
	if err != nil {
		return refusal(err)
	}
	a := backup.Archive{Path: made.Path, Size: made.Size, Manifest: made.Manifest, Signer: backup.Own}
	if made.Manifest != nil {
		a.Modified = made.Manifest.Made.Local()
	}
	events.done(&backupv1.Done{Archive: archive(a), Signer: signer(backup.Own), Problems: made.Manifest.Failed, Pruned: made.Pruned})
	return nil
}

// source resolves a snapshot ID or archive path/name to its filesystem path.
func (s *service) source(path, id string) (string, error) {
	if id != "" {
		return s.backup.FindSnapshot(id)
	}
	return s.backup.Find(path)
}

func (s *service) Verify(ctx context.Context, request *backupv1.VerifyRequest, out backupv1connect.BackupServiceVerifyServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	path, err := s.source(request.GetPath(), request.GetSnapshot())
	if err != nil {
		return refusal(err)
	}
	events := &sender{ctx: ctx, send: out.Send}
	verdict, err := s.backup.Verify(ctx, path, events.progress)
	if err != nil {
		return refusal(err)
	}
	done := &backupv1.Done{Signer: signer(verdict.Signer), Problems: verdict.Problems}
	if request.GetSnapshot() == "" {
		done.Archive = archive(s.backup.Look(path))
	}
	events.done(done)
	return nil
}

func (s *service) Restore(ctx context.Context, request *backupv1.RestoreRequest, out backupv1connect.BackupServiceRestoreServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	path, err := s.source(request.GetPath(), request.GetSnapshot())
	if err != nil {
		return refusal(err)
	}
	events := &sender{ctx: ctx, send: out.Send}
	outcome, err := s.backup.Restore(ctx, path, backup.Restoring{Profiles: request.GetProfiles(), Alone: request.GetAlone(),
		Common: request.GetCommon(), As: request.GetAs(), Trust: request.GetTrust(), Others: request.GetOthers(),
		Window: server.WindowID(ctx)}, events.progress)
	if untrusted, ok := errors.AsType[*backup.UntrustedError](err); ok {
		events.done(&backupv1.Done{Signer: signer(untrusted.Signer), Untrusted: true, Key: untrusted.Key, Problems: []string{err.Error()}})
		return nil
	}
	if err != nil {
		return refusal(err)
	}
	done := &backupv1.Done{Signer: signer(outcome.Signer), Written: int32(outcome.Written), Kept: outcome.Kept,
		Problems: outcome.Failed, Undo: outcome.Undo, Fewer: outcome.Fewer, Windows: int32(outcome.Windows)}
	for _, parked := range outcome.Parked {
		done.Parked = append(done.Parked, &backupv1.Parked{Path: parked.Path, Staged: parked.Staged, Reason: parked.Reason})
	}
	events.done(done)
	return nil
}

func (s *service) Remove(ctx context.Context, request *backupv1.RemoveRequest) (*backupv1.RemoveResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	path, err := s.backup.Find(request.GetPath())
	if err != nil {
		return nil, refusal(err)
	}
	if err := s.backup.Remove(ctx, path); err != nil {
		return nil, refusal(err)
	}
	return &backupv1.RemoveResponse{}, nil
}

func (s *service) Prune(ctx context.Context, request *backupv1.PruneRequest) (*backupv1.PruneResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	removed, err := s.backup.Prune(ctx, int(request.GetKeep()))
	if err != nil {
		return nil, refusal(err)
	}
	return &backupv1.PruneResponse{Removed: removed}, nil
}

func (s *service) Snapshots(ctx context.Context, _ *backupv1.SnapshotsRequest) (*backupv1.SnapshotsResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	snapshots, err := s.backup.Snapshots()
	if err != nil {
		return nil, err
	}
	response := &backupv1.SnapshotsResponse{Kept: int32(s.config.GetInt(backupconfig.Snapshots))}
	for _, one := range snapshots {
		response.Snapshots = append(response.Snapshots, snapshot(one))
	}
	return response, nil
}

func (s *service) Snapshot(ctx context.Context, request *backupv1.SnapshotRequest) (*backupv1.SnapshotResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	id, err := s.backup.Snapshot(ctx, request.GetLabel())
	if err != nil {
		return nil, refusal(err)
	}
	response := &backupv1.SnapshotResponse{}
	if id == "" {
		return response, nil
	}
	snapshots, err := s.backup.Snapshots()
	if err != nil {
		return nil, err
	}
	for _, one := range snapshots {
		if one.ID == id {
			response.Snapshot = snapshot(one)
		}
	}
	return response, nil
}

func (s *service) RemoveSnapshot(ctx context.Context, request *backupv1.RemoveSnapshotRequest) (*backupv1.RemoveSnapshotResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	dir, err := s.backup.FindSnapshot(request.GetId())
	if err != nil {
		return nil, refusal(err)
	}
	if err := s.backup.RemoveSnapshot(ctx, dir); err != nil {
		return nil, refusal(err)
	}
	return &backupv1.RemoveSnapshotResponse{}, nil
}

func (s *service) PruneSnapshots(ctx context.Context, request *backupv1.PruneSnapshotsRequest) (*backupv1.PruneSnapshotsResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	removed, err := s.backup.PruneSnapshots(ctx, int(request.GetKeep()))
	if err != nil {
		return nil, refusal(err)
	}
	return &backupv1.PruneSnapshotsResponse{Removed: int32(removed)}, nil
}

func (s *service) Contents(ctx context.Context, request *backupv1.ContentsRequest) (*backupv1.ContentsResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	contents, left, err := s.backup.Contents(backup.Ask{Profiles: request.GetProfiles(), Alone: request.GetAlone(), Bare: request.GetBare()})
	if err != nil {
		return nil, refusal(err)
	}
	response := &backupv1.ContentsResponse{Left: left}
	for _, c := range contents {
		response.Parts = append(response.Parts, &backupv1.Part{Title: c.Title, Kind: c.Kind.String(), Files: int32(c.Files), Bytes: c.Bytes})
		response.Files += int32(c.Files)
		response.Bytes += c.Bytes
	}
	return response, nil
}

func (s *service) Check(ctx context.Context, request *backupv1.CheckRequest, out backupv1connect.BackupServiceCheckServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	events := &sender{ctx: ctx, send: out.Send}
	var found []backup.Damage
	var err error
	if request.GetMend() {
		found, err = s.backup.Mend(ctx, func(line string) { events.progress(line, -1, -1) })
	} else {
		events.progress("Checking every database...", -1, -1)
		found, err = s.backup.Check(ctx)
	}
	if err != nil {
		return refusal(err)
	}
	done := &backupv1.Done{}
	for _, d := range found {
		done.Damage = append(done.Damage, &backupv1.Damage{Profile: d.Profile, Title: d.Title, Path: d.Path, Problem: d.Problem,
			Restored: d.Restored, Failure: d.Failure, Copy: d.Copy})
	}
	events.done(done)
	return nil
}

// refusal maps backup errors to Connect error codes.
func refusal(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if errors.Is(err, backup.ErrBusy) {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, "Backup task cancelled.")
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}
