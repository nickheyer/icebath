package server

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// saveChunk caps the byte size of each SaveResponse data chunk.
const saveChunk = 1 << 20

// restoreBatch is the target session count per Restore import batch; compaction chains stay in a single batch.
const restoreBatch = 20

func (s *service) Export(ctx context.Context, request *sessionsv1.ExportRequest) (*sessionsv1.ExportResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.ExportRequest)
	request.Filter = filter
	limit := int64(s.config.GetInt(sessionsconfig.MaxExportMessages))
	capped := request.GetCapped() && limit > 0
	// Pre-check session size before loading into memory when capped is requested.
	if capped {
		listed, _, err := sessions.ListBare(ctx, store, request.GetFilter())
		if err != nil {
			return nil, failure(err)
		}
		for _, session := range listed {
			if _, err := store.ExportSafe(ctx, session.GetId(), limit); err != nil {
				return nil, failure(err)
			}
		}
	}
	transcripts, err := store.Export(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	if capped {
		for _, transcript := range transcripts {
			if count := int64(len(transcript.GetMessages())); count > limit {
				return nil, sessions.TooLarge(transcript.GetSession().GetId(), count, limit)
			}
		}
	}
	return &sessionsv1.ExportResponse{Transcripts: transcripts}, nil
}

// Import validates all transcripts up front and stores them into their target profiles.
// When once is set, previously imported third-party conversations are skipped and returned in Existing.
func (s *service) Import(ctx context.Context, request *sessionsv1.ImportRequest) (*sessionsv1.ImportResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	for _, transcript := range request.GetTranscripts() {
		if transcript.GetSession() == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "Transcript has no session; nothing was imported.")
		}
	}
	if err := export.Check(request.GetTranscripts()); err != nil {
		return nil, err
	}
	var transcripts []*sessionsv1.Transcript
	var existing []string
	// Cache imported session holdings per (profile, source) to list each pair at most once.
	kept := map[[2]string]*sessions.Held{}
	for _, transcript := range request.GetTranscripts() {
		profile, err := s.profile(ctx, transcript.GetSession().GetProfile())
		if err != nil {
			return nil, err
		}
		transcript.Session.Profile = profile
		if request.GetOnce() {
			if held, ok, err := s.held(ctx, store, kept, transcript); err != nil {
				return nil, failure(err)
			} else if ok {
				existing = append(existing, held)
				continue
			}
		}
		transcripts = append(transcripts, transcript)
	}
	response := &sessionsv1.ImportResponse{}
	if len(transcripts) > 0 {
		// Profiles are already resolved on each transcript above, so pass "" as default profile.
		if response, err = store.Import(ctx, "", transcripts); err != nil {
			return nil, failure(err)
		}
		// Prune shadowed provider compaction checkpoints once all rows are stored.
		export.ShedImported(ctx, store, s.transports, response.GetIds())
	}
	// Merge pre-existing matches with any concurrent duplicates detected during store.Import.
	response.Existing = append(existing, response.GetExisting()...)
	return response, nil
}

// held looks up the existing session ID for a previously imported transcript, caching entries per (profile, source).
func (s *service) held(ctx context.Context, store sessions.Store, kept map[[2]string]*sessions.Held,
	transcript *sessionsv1.Transcript) (string, bool, error) {
	imported, ok := sessions.ImportedOf(transcript)
	if !ok {
		return "", false, nil
	}
	of := [2]string{transcript.GetSession().GetProfile(), transcript.GetSession().GetSource()}
	held := kept[of]
	if held == nil {
		stored, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: of[0], Source: of[1], IncludeArchived: true, IncludeHidden: true,
			IncludeEmpty: true, IncludeChildren: true})
		if err != nil {
			return "", false, err
		}
		held = sessions.Holdings(stored)
		kept[of] = held
	}
	id, found := held.Of(imported)
	return id, found, nil
}

// Save streams session export progress, stdout chunks, or dry-run matches for the requested profile.
func (s *service) Save(ctx context.Context, request *sessionsv1.SaveRequest, stream sessionsv1connect.SessionServiceSaveServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	store, err := s.store()
	if err != nil {
		return err
	}
	r := export.Request{Format: request.GetFormat(), Filter: request.GetFilter(), Profile: cfg.Profile(), Prompts: request.GetPrompts(),
		Redact: request.GetRedact(), Raw: request.GetRaw(), Lineage: request.GetLineage(), Upload: request.GetUpload(), Public: request.GetPublic(),
		Token: cmp.Or(strings.TrimSpace(request.GetToken()), export.Token(cfg.Getenv)), Endpoint: cfg.Getenv("HF_ENDPOINT"),
		Known: status.Secrets(cfg), Tools: s.tools, Config: cfg,
		Client: web.Client(cfg, 0, true), DeleteAfter: request.GetDeleteAfter(), Force: request.GetForce(),
		Output: strings.TrimSpace(request.GetOutput()), Folder: export.Exports(cfg.ProfileDir(cfg.Profile())), DryRun: request.GetDryRun()}
	base := strings.TrimSpace(request.GetBase())
	if ref := strings.TrimSpace(request.GetSession()); ref != "" {
		session, err := s.resolved(ctx, store, cfg.Profile(), ref)
		if err != nil {
			return err
		}
		r.ID, base = session.GetId(), cmp.Or(session.GetDirectory(), base)
	}
	// Resolve relative output paths against the session working directory or request base directory.
	if output := fsx.ExpandHome(r.Output); output != "" && output != "-" && !filepath.IsAbs(output) {
		if base == "" {
			return connect.NewError(connect.CodeInvalidArgument, "Provide an absolute path because the session has no working directory.")
		}
		joined := filepath.Join(base, output)
		if strings.HasSuffix(output, "/") || strings.HasSuffix(output, string(filepath.Separator)) {
			joined += string(filepath.Separator)
		}
		r.Output = joined
	}
	out := &saving{stream: stream}
	err = export.Run(ctx, s, r, out)
	if out.err != nil {
		return out.err
	}
	if err != nil {
		return stream.Send(&sessionsv1.SaveResponse{Line: strs.Sentence(rpcerr.Reason(ctx, err)), Done: true, Failed: true})
	}
	return stream.Send(&sessionsv1.SaveResponse{Done: true})
}

// Importers lists registered third-party session importers and their configured directories.
func (s *service) Importers(ctx context.Context, request *sessionsv1.ImportersRequest) (*sessionsv1.ImportersResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &sessionsv1.ImportersResponse{}
	for _, importer := range s.sessions.Importers() {
		response.Importers = append(response.Importers, described(importer, cfg))
	}
	return response, nil
}

// described converts an Importer into its protobuf summary for cfg.
func described(importer sessions.Importer, cfg *config.Config) *sessionsv1.Importer {
	return &sessionsv1.Importer{Name: importer.Name, Title: importer.Title, Folder: importer.Root(cfg.Getenv)}
}

// Importable lists discoverable sessions for the named importer in the requested profile.
func (s *service) Importable(ctx context.Context, request *sessionsv1.ImportableRequest) (*sessionsv1.ImportableResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, ok := s.sessions.Importer(request.GetImporter())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "No session importer registered for "+request.GetImporter()+".")
	}
	root := importer.Root(cfg.Getenv)
	response := &sessionsv1.ImportableResponse{Folder: root}
	for _, f := range importer.Discover(root, int(request.GetLimit())) {
		response.Sessions = append(response.Sessions, &sessionsv1.Importable{Path: f.Path, Title: f.Title, Directory: f.Directory,
			Modified: timestamppb.New(f.Modified), Messages: int32(f.Turns())})
	}
	return response, nil
}

// Adopt imports a session file using the specified or matching importer, returning Choices if ambiguous.
func (s *service) Adopt(ctx context.Context, request *sessionsv1.AdoptRequest) (*sessionsv1.AdoptResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	path := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(request.GetPath())))
	if !fsx.IsFile(path) {
		return nil, connect.NewError(connect.CodeNotFound, "File not found: "+request.GetPath()+".")
	}
	claimed := s.sessions.Claim(path, cfg.Getenv)
	if name := request.GetImporter(); name != "" {
		importer, ok := s.sessions.Importer(name)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "No session importer registered for "+name+".")
		}
		claimed = []sessions.Importer{importer}
	}
	if len(claimed) != 1 {
		if len(claimed) == 0 {
			claimed = s.sessions.Importers()
		}
		response := &sessionsv1.AdoptResponse{}
		for _, importer := range claimed {
			response.Choices = append(response.Choices, described(importer, cfg))
		}
		return response, nil
	}
	importer := claimed[0]
	f, err := importer.Parse(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Cannot read "+path+". "+strs.Sentence(err.Error()))
	}
	if f.Turns() == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, path+" has no messages.")
	}
	imported, err := s.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{f.Transcript(importer.Title, cfg.Profile())},
		Once: true})
	if err != nil {
		return nil, err
	}
	response := &sessionsv1.AdoptResponse{Title: importer.Title, Profile: cfg.Profile()}
	switch {
	case len(imported.GetExisting()) > 0:
		response.SessionId, response.Before = imported.GetExisting()[0], true
	case len(imported.GetIds()) > 0:
		response.SessionId = imported.GetIds()[0]
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Session was not imported.")
	}
	return response, nil
}

// Restore validates a JSONL backup in a first streaming pass, then imports missing sessions in dependency-ordered
// batches during a second pass while streaming progress to the client.
func (s *service) Restore(ctx context.Context, request *sessionsv1.RestoreRequest, stream sessionsv1connect.SessionServiceRestoreServerStream) error {
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	store, err := s.store()
	if err != nil {
		return err
	}
	fail := func(text string) error {
		return stream.Send(&sessionsv1.RestoreResponse{Line: text, Done: true, Failed: true})
	}
	path := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(request.GetPath())))
	if err := stream.Send(&sessionsv1.RestoreResponse{Status: "Reading " + filepath.Base(path)}); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return fail("Cannot read " + path + ". " + strs.Sentence(err.Error()))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fail("Cannot read " + path + ". " + strs.Sentence(err.Error()))
	}
	backup, err := export.ReadBackup(file, info.Size())
	if err != nil {
		return fail("Cannot read " + path + ". " + strs.Sentence(err.Error()))
	}
	if problems := backup.Problems; len(problems) > 0 {
		for _, problem := range problems {
			if err := stream.Send(&sessionsv1.RestoreResponse{Line: problem.String(), Tone: sessionsv1.Tone_TONE_WARN}); err != nil {
				return err
			}
		}
		if len(problems) == 1 {
			return fail("Restore aborted: 1 line in " + path + " is invalid. Fix or remove it and try again.")
		}
		return fail("Restore aborted: " + strs.Count(len(problems), "line") + " in " + path + " are invalid. " +
			"Fix or remove them and try again.")
	}
	total := backup.Sessions()
	if total == 0 {
		return stream.Send(&sessionsv1.RestoreResponse{Line: path + " contains no sessions.", Tone: sessionsv1.Tone_TONE_WARN, Done: true})
	}
	restored, there, detached, done := 0, 0, 0, 0
	var sent error
	err = backup.Batches(restoreBatch, func(batch []*sessionsv1.Transcript) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, t := range batch {
			t.Session.Profile = profile
		}
		done += len(batch)
		status := "Restoring " + strs.Number(float64(done)) + " of " + strs.Count(total, "session")
		if sent = stream.Send(&sessionsv1.RestoreResponse{Status: status}); sent != nil {
			return sent
		}
		response, err := store.Import(ctx, profile, batch)
		if err != nil {
			return failure(err)
		}
		export.ShedImported(ctx, store, s.transports, response.GetIds())
		restored, there, detached = restored+len(response.GetIds()), there+len(response.GetSkipped()), detached+int(response.GetDetached())
		return nil
	})
	switch {
	case sent != nil:
		return sent
	case err != nil:
		return fail(strs.Sentence(rpcerr.Reason(ctx, err)))
	}
	lines := []string{"Restored " + strs.Count(restored, "session") + " into " + profile + "."}
	switch {
	case there == 1:
		lines = append(lines, "  1 session already existed and was skipped.")
	case there > 1:
		lines = append(lines, "  "+strs.Count(there, "session")+" already existed and were skipped.")
	}
	switch {
	case detached == 1:
		lines = append(lines, "  1 session was restored without its parent because the parent is missing from both the backup and "+profile+".")
	case detached > 1:
		lines = append(lines, "  "+strs.Count(detached, "session")+" were restored without their parents because those parents are missing from "+
			"both the backup and "+profile+".")
	}
	for i, line := range lines {
		tone := sessionsv1.Tone_TONE_UNSPECIFIED
		if i == 0 {
			tone = sessionsv1.Tone_TONE_GOOD
		}
		if err := stream.Send(&sessionsv1.RestoreResponse{Line: line, Tone: tone}); err != nil {
			return err
		}
	}
	return stream.Send(&sessionsv1.RestoreResponse{Done: true})
}

// saving adapts export.Out to a SaveResponse stream, latching the first send error.
type saving struct {
	stream sessionsv1connect.SessionServiceSaveServerStream
	err    error
}

func (o *saving) send(response *sessionsv1.SaveResponse) error {
	if o.err == nil {
		o.err = o.stream.Send(response)
	}
	return o.err
}

func (o *saving) Line(text string, said sessions.Tone) {
	o.send(&sessionsv1.SaveResponse{Line: text, Tone: tone(said)})
}

func (o *saving) Print(data []byte) error {
	for start := 0; start < len(data); start += saveChunk {
		if err := o.send(&sessionsv1.SaveResponse{Data: data[start:min(start+saveChunk, len(data))]}); err != nil {
			return err
		}
	}
	return nil
}

func (o *saving) Preview(_ *sessionsv1.Filter, matches []*sessionsv1.Session) {
	if len(matches) == 0 {
		o.send(&sessionsv1.SaveResponse{Line: "No matching sessions; nothing would be saved."})
		return
	}
	o.send(&sessionsv1.SaveResponse{Matches: matches})
}
