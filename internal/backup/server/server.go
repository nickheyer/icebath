package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	backup *backup.Backup

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	removes          server.Receipts[*backupv1.RemoveResponse]
	prunes           server.Receipts[*backupv1.PruneResponse]
	snapshots        server.Receipts[*backupv1.SnapshotResponse]
	snapshotRemovals server.Receipts[*backupv1.RemoveSnapshotResponse]
	snapshotPrunes   server.Receipts[*backupv1.PruneSnapshotsResponse]
	uploads, parts   server.Receipts[*backupv1.UploadResponse]
}

// lasting returns the context the work of a request runs under: one the caller's leaving does not end when the request carries a
// request ID, so the first request finishes what it started and its repeat gets the answer.
func lasting(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register registers the backup service and returns the slash command verb handler.
func Register(host *server.Server, cfg *config.Config, bk *backup.Backup) *Verbs {
	host.Register(&service{config: cfg, backup: bk})
	return &Verbs{config: cfg, backup: bk}
}

func (s *service) Mount(services *connect.Server) {
	backupv1connect.RegisterBackupServiceHandler(services, s)
}

// Guards keeps restoring, and moving archives between the server and a client, to the user. A restore writes back every setting,
// allowlist and key an archive or snapshot holds, which can turn on what has since been turned off, writes ConfigService.Set admits only
// with CanLower. A download hands every profile's keys to the caller, and an upload is what a restore of a client's archive starts from.
func (s *service) Guards() map[string]string {
	return map[string]string{
		backupv1connect.BackupServiceRestoreProcedure:    server.CanLower,
		backupv1connect.BackupServiceDownloadProcedure:   server.CanLower,
		backupv1connect.BackupServiceUploadProcedure:     server.CanLower,
		backupv1connect.BackupServiceUploadPartProcedure: server.CanLower,
	}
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

// archive converts a backup Archive to its protobuf representation. Its texts come from the archive, so each is made safe to show, and
// only the path, which later calls take, is sent as it is.
func archive(a backup.Archive) *backupv1.Archive {
	out := &backupv1.Archive{Path: a.Path, Name: backup.Shown(a.Name()), Size: a.Size, Made: timestamppb.New(a.Modified),
		Reason: backup.Shown(a.Reason()), Signer: signer(a.Signer), Problem: backup.Shown(a.Problem)}
	if m := a.Manifest; m != nil {
		out.Profiles, out.Shared, out.Secrets, out.Files, out.Bytes = backup.ShownAll(m.Profiles), m.Shared, m.Secrets, int32(len(m.Members)),
			m.Bytes()
		out.Failed, out.Left = backup.ShownAll(m.Failed), backup.ShownAll(m.Left)
		out.Version, out.Host, out.Key = backup.Shown(m.Version), backup.Shown(m.Host), backup.Shown(m.Key)
	}
	return out
}

// snapshot converts a backup Snapshot to its protobuf representation, its texts made safe to show.
func snapshot(s backup.Snapshot) *backupv1.Snapshot {
	out := &backupv1.Snapshot{Id: s.ID, Label: backup.Shown(s.Label()), Signer: signer(s.Signer), Problem: backup.Shown(s.Problem)}
	if m := s.Manifest; m != nil {
		out.Made, out.Reason, out.Files, out.Bytes = timestamppb.New(m.Made), backup.Shown(m.Reason), int32(len(m.Members)), m.Bytes()
		out.Failed, out.Skipped, out.Profiles, out.Shared = backup.ShownAll(m.Failed), backup.ShownAll(m.Skipped),
			backup.ShownAll(m.Profiles), m.Shared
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
		response.Last = &backupv1.Last{At: timestamppb.New(last.At), What: last.What, Taken: last.Taken, Failure: backup.Shown(last.Failure)}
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

// progress emits line and progress percentage events. A line can name a member of the backup, so it is made safe to show.
func (s *sender) progress(line string, done, total int) {
	if line != "" {
		s.event(&backupv1.Event{Kind: &backupv1.Event_Line{Line: backup.Shown(line)}})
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
	events.done(&backupv1.Done{Archive: archive(a), Signer: signer(backup.Own), Problems: backup.ShownAll(made.Manifest.Failed),
		Pruned: made.Pruned})
	return nil
}

// source resolves what a request names, exactly one of an archive path, a snapshot ID and an upload, to its path on this computer.
func (s *service) source(path, id, upload string) (string, error) {
	path, id, upload = strings.TrimSpace(path), strings.TrimSpace(id), strings.TrimSpace(upload)
	named := 0
	for _, one := range []string{path, id, upload} {
		if one != "" {
			named++
		}
	}
	switch {
	case named == 0:
		return "", connect.NewError(connect.CodeInvalidArgument, "Name an archive path, a snapshot or an upload.")
	case named > 1:
		return "", connect.NewError(connect.CodeInvalidArgument, "Name one of an archive path, a snapshot and an upload, not several.")
	case upload != "":
		return s.backup.Uploaded(upload)
	case id != "":
		return s.backup.FindSnapshot(id)
	}
	return s.backup.Find(path)
}

func (s *service) Verify(ctx context.Context, request *backupv1.VerifyRequest, out backupv1connect.BackupServiceVerifyServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	path, err := s.source(request.GetPath(), request.GetSnapshot(), request.GetUpload())
	if err != nil {
		return refusal(err)
	}
	events := &sender{ctx: ctx, send: out.Send}
	verdict, err := s.backup.Verify(ctx, path, events.progress)
	if err != nil {
		return refusal(err)
	}
	done := &backupv1.Done{Signer: signer(verdict.Signer), Problems: backup.ShownAll(verdict.Problems)}
	if strings.TrimSpace(request.GetSnapshot()) == "" {
		done.Archive = archive(s.backup.Look(path))
	}
	events.done(done)
	return nil
}

func (s *service) Restore(ctx context.Context, request *backupv1.RestoreRequest, out backupv1connect.BackupServiceRestoreServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	path, err := s.source(request.GetPath(), request.GetSnapshot(), request.GetUpload())
	if err != nil {
		return refusal(err)
	}
	events := &sender{ctx: ctx, send: out.Send}
	outcome, err := s.backup.Restore(ctx, path, backup.Restoring{Profiles: request.GetProfiles(), Alone: request.GetAlone(),
		Common: request.GetCommon(), As: request.GetAs(), Trust: request.GetTrust(), Others: request.GetOthers(),
		Window: server.WindowID(ctx)}, events.progress)
	if untrusted, ok := errors.AsType[*backup.UntrustedError](err); ok {
		events.done(&backupv1.Done{Signer: signer(untrusted.Signer), Untrusted: true, Key: backup.Shown(untrusted.Key),
			Problems: []string{backup.Shown(err.Error())}})
		return nil
	}
	if err != nil {
		return refusal(err)
	}
	// A restore that wrote the backup has used the upload, and one that stopped for the windows of other clients keeps it for the
	// request sent again.
	if upload := strings.TrimSpace(request.GetUpload()); upload != "" && outcome.Windows == 0 {
		s.backup.Discard(upload)
	}
	events.done(restored(outcome))
	return nil
}

// restored converts a finished restore to its Done. Every text in it that can carry a name the archive chose is made safe to show, and
// only the paths of parked files, which a client may act on, are sent as they are.
func restored(outcome backup.Outcome) *backupv1.Done {
	done := &backupv1.Done{Signer: signer(outcome.Signer), Written: int32(outcome.Written), Problems: backup.ShownAll(outcome.Failed),
		Undo: outcome.Undo, Fewer: backup.ShownAll(outcome.Fewer), Windows: int32(outcome.Windows)}
	for _, kept := range outcome.Kept {
		done.Kept = append(done.Kept, &backupv1.Kept{Member: backup.Shown(kept.Member), How: kept.How})
	}
	_, done.Relinked = backup.Relinked(outcome.Kept)
	if len(outcome.Parked) > 0 {
		done.Staging = backup.Staging(len(outcome.Parked))
	}
	for _, parked := range outcome.Parked {
		done.Parked = append(done.Parked, &backupv1.Parked{Path: parked.Path, Staged: parked.Staged, Reason: backup.Shown(parked.Reason),
			Said: backup.Staged(parked.Path, parked.Staged, parked.Reason)})
	}
	return done
}

func (s *service) Remove(ctx context.Context, request *backupv1.RemoveRequest) (*backupv1.RemoveResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.removes.Once(ctx, strings.TrimSpace(request.GetPath()), key, func() (*backupv1.RemoveResponse, error) {
		path, err := s.backup.Find(request.GetPath())
		if err != nil {
			return nil, refusal(err)
		}
		if err := s.backup.Remove(lasting(ctx, key), path); err != nil {
			return nil, refusal(err)
		}
		return &backupv1.RemoveResponse{}, nil
	})
}

func (s *service) Prune(ctx context.Context, request *backupv1.PruneRequest) (*backupv1.PruneResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.prunes.Once(ctx, "", key, func() (*backupv1.PruneResponse, error) {
		removed, err := s.backup.Prune(lasting(ctx, key), int(request.GetKeep()))
		if err != nil {
			return nil, refusal(err)
		}
		return &backupv1.PruneResponse{Removed: removed}, nil
	})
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
	key := request.GetRequestId()
	return s.snapshots.Once(ctx, "", key, func() (*backupv1.SnapshotResponse, error) {
		id, err := s.backup.Snapshot(lasting(ctx, key), request.GetLabel())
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
	})
}

func (s *service) RemoveSnapshot(ctx context.Context, request *backupv1.RemoveSnapshotRequest) (*backupv1.RemoveSnapshotResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.snapshotRemovals.Once(ctx, strings.TrimSpace(request.GetId()), key, func() (*backupv1.RemoveSnapshotResponse, error) {
		dir, err := s.backup.FindSnapshot(request.GetId())
		if err != nil {
			return nil, refusal(err)
		}
		if err := s.backup.RemoveSnapshot(lasting(ctx, key), dir); err != nil {
			return nil, refusal(err)
		}
		return &backupv1.RemoveSnapshotResponse{}, nil
	})
}

func (s *service) PruneSnapshots(ctx context.Context, request *backupv1.PruneSnapshotsRequest) (*backupv1.PruneSnapshotsResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.snapshotPrunes.Once(ctx, "", key, func() (*backupv1.PruneSnapshotsResponse, error) {
		removed, err := s.backup.PruneSnapshots(lasting(ctx, key), int(request.GetKeep()))
		if err != nil {
			return nil, refusal(err)
		}
		return &backupv1.PruneSnapshotsResponse{Removed: int32(removed)}, nil
	})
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
		done.Damage = append(done.Damage, &backupv1.Damage{Profile: d.Profile, Title: backup.Shown(d.Title), Path: d.Path,
			Problem: backup.Shown(d.Problem), Restored: d.Restored, Failure: backup.Shown(d.Failure), Copy: d.Copy})
	}
	events.done(done)
	return nil
}

// downloadChunk is the most archive bytes one DownloadResponse carries.
const downloadChunk = 1 << 20

// Download sends the archive the request names: a first message that names and describes it, its bytes in pieces of downloadChunk, and
// a last message with the size and SHA-256 of every byte sent.
func (s *service) Download(ctx context.Context, request *backupv1.DownloadRequest,
	stream backupv1connect.BackupServiceDownloadServerStream) error {
	if err := scope(ctx); err != nil {
		return err
	}
	a, file, err := s.backup.Open(request.GetPath())
	if err != nil {
		return refusal(err)
	}
	defer file.Close()
	if err := stream.Send(&backupv1.DownloadResponse{FileName: backup.Shown(a.Name()), Archive: archive(a)}); err != nil {
		return err
	}
	digest := sha256.New()
	var size int64
	for {
		// Each piece is a slice of its own, since a sent message may still hold its bytes.
		piece := make([]byte, downloadChunk)
		n, err := io.ReadFull(file, piece)
		if n > 0 {
			digest.Write(piece[:n])
			size += int64(n)
			if err := stream.Send(&backupv1.DownloadResponse{Chunk: piece[:n]}); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return connect.NewError(connect.CodeInternal, "Could not read the archive "+backup.Shown(a.Name())+": "+
				strs.Sentence(err.Error()))
		}
	}
	return stream.Send(&backupv1.DownloadResponse{Size: size, Sha256: hex.EncodeToString(digest.Sum(nil))})
}

// Upload stores an archive a client sends in a client stream for a later Verify or Restore, which name it by the upload the answer
// gives.
func (s *service) Upload(ctx context.Context, stream backupv1connect.BackupServiceUploadServerStream) (*backupv1.UploadResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	// The first message carries the request ID, so it is read before the upload starts and handed to it as its first part.
	first, received := stream.Receive()
	ran := false
	answer, err := s.uploads.Once(ctx, "", first.GetRequestId(), func() (*backupv1.UploadResponse, error) {
		ran = true
		opened := false
		stored, err := s.backup.Upload(func() ([]byte, error) {
			if !opened {
				opened = true
				if received != nil {
					return nil, received
				}
				return first.GetChunk(), nil
			}
			part, err := stream.Receive()
			if err != nil {
				return nil, err
			}
			return part.GetChunk(), nil
		})
		if err != nil {
			return nil, refusal(err)
		}
		return uploaded(stored), nil
	})
	if !ran && received == nil {
		// The answer is the one the first request with this ID got. A client still sending the archive takes no answer, and one in this
		// process would wait on its next part for ever, so what it sends is read to its end and dropped first.
		for {
			if _, err := stream.Receive(); err != nil {
				break
			}
		}
	}
	return answer, err
}

// UploadPart stores one part of an archive a client sends in unary calls.
func (s *service) UploadPart(ctx context.Context, request *backupv1.UploadPartRequest) (*backupv1.UploadResponse, error) {
	if err := scope(ctx); err != nil {
		return nil, err
	}
	upload := strings.TrimSpace(request.GetUpload())
	return s.parts.Once(ctx, upload, request.GetRequestId(), func() (*backupv1.UploadResponse, error) {
		stored, err := s.backup.UploadPart(upload, request.GetOffset(), request.GetChunk(), request.GetLast())
		if err != nil {
			return nil, refusal(err)
		}
		return uploaded(stored), nil
	})
}

// uploaded converts what an upload stored to its answer.
func uploaded(stored backup.Uploaded) *backupv1.UploadResponse {
	out := &backupv1.UploadResponse{Upload: stored.ID, Size: stored.Size, Sha256: stored.SHA256, Expires: stored.Expires.Unix()}
	if stored.Archive != nil {
		out.Archive = archive(*stored.Archive)
	}
	return out
}

// refusal maps backup errors to Connect error codes, with a text safe to show, since an error can name a member of the backup.
func refusal(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if refused, ok := errors.AsType[*backup.UploadError](err); ok {
		if refused.Gone {
			return connect.NewError(connect.CodeNotFound, backup.Shown(refused.Error()))
		}
		return connect.NewError(connect.CodeInvalidArgument, backup.Shown(refused.Error()))
	}
	if errors.Is(err, backup.ErrBusy) {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, "Backup task cancelled.")
	}
	return connect.NewError(connect.CodeFailedPrecondition, backup.Shown(err.Error()))
}
