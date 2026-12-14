package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// localHostClient reports whether ctx originates in-process or from a local control-channel ticket with host-wide interactive reach.
func localHostClient(ctx context.Context) bool {
	if !server.Remote(ctx) {
		return true
	}
	grant, ticketed := server.Granted(ctx)
	return ticketed && grant.Purpose == server.PurposeInteractive && grant.Scope == server.ScopeHost &&
		!strings.HasPrefix(grant.Subject, server.LoginSubjectPrefix)
}

// Save streams session export progress, stdout chunks, or dry-run matches for the requested profile.
func (s *service) Save(ctx context.Context, request *sessionsv1.SaveRequest, stream sessionsv1connect.SessionServiceSaveServerStream) error {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	if f := request.GetFilter(); f != nil && f.GetProfile() != "" {
		if _, err := s.profileConfig(ctx, f.GetProfile()); err != nil {
			return err
		}
	}
	if !localHostClient(ctx) && !request.GetUpload() && !request.GetDryRun() {
		out := strings.TrimSpace(request.GetOutput())
		if strings.TrimSpace(request.GetBase()) != "" || (out != "" && out != "-") {
			return connect.NewError(connect.CodePermissionDenied,
				"Remote clients can stream exports with output \"-\" or write to the default profile exports folder by leaving output blank.")
		}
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
	cfg, err := s.profileConfig(ctx, request.GetProfile())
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
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, ok := s.sessions.Importer(request.GetImporter())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "No session importer registered for "+request.GetImporter()+".")
	}
	root := importer.Root(cfg.Getenv)
	response := &sessionsv1.ImportableResponse{Folder: root}
	response.Host, _ = os.Hostname()
	var found []*sessions.Imported
	if limit, offset := int(request.GetLimit()), int(request.GetOffset()); limit <= 0 && offset <= 0 {
		found = importer.Discover(root, 0)
	} else {
		if limit <= 0 {
			limit = importablePage
		}
		next, unreadable := 0, 0
		found, next, unreadable = importer.Page(root, offset, min(limit, importableMost))
		response.NextOffset, response.Unreadable = int32(next), int32(unreadable)
	}
	for _, f := range found {
		response.Sessions = append(response.Sessions, &sessionsv1.Importable{Path: f.Path, Title: f.Title, Directory: f.Directory,
			Modified: timestamppb.New(f.Modified), Messages: int32(f.Turns()), Excerpt: f.Excerpt(importableExcerpt),
			Handle: sessions.Handle(importer.Name, f.Path)})
	}
	return response, nil
}

// Limits of a page of importable conversations: the default and the largest page, and the characters kept of each excerpt.
const (
	importablePage    = 50
	importableMost    = 200
	importableExcerpt = 200
)

// Adopt imports a session file using the specified or matching importer, returning Choices if ambiguous.
func (s *service) Adopt(ctx context.Context, request *sessionsv1.AdoptRequest) (*sessionsv1.AdoptResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, f, choices, err := s.foreign(ctx, cfg, request.GetHandle(), request.GetPath(), request.GetImporter())
	if err != nil {
		return nil, err
	}
	if f == nil {
		return &sessionsv1.AdoptResponse{Choices: choices}, nil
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

// foreign reads the session file another agent wrote, named by handle or by the path written, with the named importer or the one that
// claims the path. When no single importer claims the path it reads nothing and returns the candidates to choose from. A request from
// the network may only name a file an importer lists in its folder, so a remote client cannot make the server read any other file.
func (s *service) foreign(ctx context.Context, cfg *config.Config, handle, written, name string) (sessions.Importer, *sessions.Imported,
	[]*sessionsv1.Importer, error) {
	if handle = strings.TrimSpace(handle); handle != "" {
		if len(handle) != sha256.Size*2 {
			return sessions.Importer{}, nil, nil, connect.NewError(connect.CodeInvalidArgument, "Unknown session. Refresh the list and try again.")
		}
		importer, path, ok := s.sessions.Handled(handle, cfg.Getenv)
		if !ok {
			return sessions.Importer{}, nil, nil, connect.NewError(connect.CodeNotFound, "That session is no longer available. Refresh the list and try again.")
		}
		f, err := s.readForeign(importer, path)
		return importer, f, nil, err
	}
	path := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(written)))
	// The remote check runs before the file is looked at, so a remote client cannot learn whether a file outside the folders exists.
	if !localHostClient(ctx) && !slices.ContainsFunc(s.sessions.Importers(), func(importer sessions.Importer) bool {
		return importer.Listing(path, importer.Root(cfg.Getenv))
	}) {
		return sessions.Importer{}, nil, nil, connect.NewError(connect.CodePermissionDenied, "A remote client can only read session files "+
			"listed in an importer's folder. Pick the session from the list of importable sessions instead.")
	}
	if !fsx.IsFile(path) {
		return sessions.Importer{}, nil, nil, connect.NewError(connect.CodeNotFound, "File not found: "+written+".")
	}
	claimed := s.sessions.Claim(path, cfg.Getenv)
	if name != "" {
		importer, ok := s.sessions.Importer(name)
		if !ok {
			return sessions.Importer{}, nil, nil, connect.NewError(connect.CodeNotFound, "No session importer registered for "+name+".")
		}
		claimed = []sessions.Importer{importer}
	}
	if len(claimed) != 1 {
		if len(claimed) == 0 {
			claimed = s.sessions.Importers()
		}
		var choices []*sessionsv1.Importer
		for _, importer := range claimed {
			choices = append(choices, described(importer, cfg))
		}
		return sessions.Importer{}, nil, choices, nil
	}
	importer := claimed[0]
	f, err := s.readForeign(importer, path)
	return importer, f, nil, err
}

// readForeign parses the session file at path with importer, refusing files over the size limit and files without messages.
func (s *service) readForeign(importer sessions.Importer, path string) (*sessions.Imported, error) {
	f, err := importer.Read(path)
	switch {
	case errors.Is(err, sessions.ErrForeignLarge):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case err != nil:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Cannot read "+path+". "+strs.Sentence(err.Error()))
	case f.Turns() == 0:
		return nil, connect.NewError(connect.CodeFailedPrecondition, path+" has no readable conversation messages.")
	}
	return f, nil
}

// Limits of a foreign transcript preview: the default and the largest page, and the characters kept of each message.
const (
	previewPage  = 40
	previewMost  = 200
	previewChars = 8000
)

// Preview reads a page of the user and assistant messages of another agent's session file without importing it, and says whether
// the file was imported into the profile before. Pages are bounded and long messages are cut, so a client never has to hold a whole
// foreign transcript to show a preview. A negative offset counts from the end.
func (s *service) Preview(ctx context.Context, request *sessionsv1.PreviewRequest) (*sessionsv1.PreviewResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, f, choices, err := s.foreign(ctx, cfg, request.GetHandle(), request.GetPath(), request.GetImporter())
	if err != nil {
		return nil, err
	}
	if f == nil {
		return &sessionsv1.PreviewResponse{Choices: choices}, nil
	}
	var turns []*sessionsv1.Message
	for _, m := range f.Messages {
		spoken := m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT
		if spoken && strings.TrimSpace(m.GetText()) != "" {
			turns = append(turns, m)
		}
	}
	limit := int(request.GetLimit())
	switch {
	case limit <= 0:
		limit = previewPage
	case limit > previewMost:
		limit = previewMost
	}
	offset := int(request.GetOffset())
	if offset < 0 {
		offset = max(len(turns)+offset, 0)
	}
	offset = min(offset, len(turns))
	page := turns[offset:min(offset+limit, len(turns))]
	response := &sessionsv1.PreviewResponse{Total: int32(len(turns)), Offset: int32(offset), Truncated: len(page) < len(turns),
		Directory: f.Directory, Title: f.Title, Importer: described(importer, cfg), Modified: timestamppb.New(f.Modified)}
	for _, m := range page {
		shown := &sessionsv1.Message{Role: m.GetRole(), Text: m.GetText(), Time: m.GetTime()}
		if cut := strs.Head(shown.GetText(), previewChars); cut != shown.GetText() {
			shown.Text, response.Truncated = cut, true
		}
		response.Messages = append(response.Messages, shown)
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	held, ok, err := s.held(ctx, store, map[[2]string]*sessions.Held{}, f.Transcript(importer.Title, cfg.Profile()))
	if err != nil {
		return nil, failure(err)
	}
	if ok {
		response.Imported = held
	}
	return response, nil
}

// Restore validates a JSONL backup in a first streaming pass, then imports missing sessions in dependency-ordered
// batches during a second pass while streaming progress to the client.
func (s *service) Restore(ctx context.Context, request *sessionsv1.RestoreRequest, stream sessionsv1connect.SessionServiceRestoreServerStream) error {
	if _, ticketed := server.Granted(ctx); ticketed && !localHostClient(ctx) {
		return connect.NewError(connect.CodePermissionDenied,
			"Restoring from a server path is not permitted for scoped tickets. Use SessionService.Import instead.")
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	profile := cfg.Profile()
	target := strings.TrimSpace(request.GetPath())
	if target == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Provide the JSONL backup file path to restore.")
	}
	path := filepath.Clean(fsx.ExpandHome(target))
	if !localHostClient(ctx) {
		allowed := fsx.Resolved(export.Exports(cfg.ProfileDir(profile)))
		resolved := fsx.Resolved(path)
		if allowed == "" || !fsx.Within(resolved, allowed) {
			return connect.NewError(connect.CodePermissionDenied,
				"Remote clients can only restore backups inside the profile exports folder. Use SessionService.Import to upload local files.")
		}
		path = resolved
	}
	store, err := s.store()
	if err != nil {
		return err
	}
	fail := func(text string) error {
		return stream.Send(&sessionsv1.RestoreResponse{Line: text, Done: true, Failed: true})
	}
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
