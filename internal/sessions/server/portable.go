package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// saveChunk caps the byte size of each SaveResponse data chunk.
const saveChunk = 1 << 20

// restoreBatch is the target session count per Restore import batch. A compaction chain stays in a single batch.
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
// When once is set, previously imported third-party conversations are skipped and returned in Existing. A request sent again with the
// request ID of an earlier one, within the profiles its transcripts name, gets that one's answer and stores nothing twice.
func (s *service) Import(ctx context.Context, request *sessionsv1.ImportRequest) (*sessionsv1.ImportResponse, error) {
	if request.GetRequestId() == "" {
		return s.importing(ctx, request)
	}
	var targets []string
	for _, transcript := range request.GetTranscripts() {
		profile, err := s.profile(ctx, transcript.GetSession().GetProfile())
		if err != nil {
			return nil, err
		}
		targets = append(targets, profile)
	}
	slices.Sort(targets)
	scope := alike(strings.Join(slices.Compact(targets), "\x00"), request)
	return s.imported.Once(ctx, scope, request.GetRequestId(), func() (*sessionsv1.ImportResponse, error) {
		return s.importing(context.WithoutCancel(ctx), request)
	})
}

// importing stores the transcripts of request into their target profiles.
func (s *service) importing(ctx context.Context, request *sessionsv1.ImportRequest) (*sessionsv1.ImportResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	for _, transcript := range request.GetTranscripts() {
		if transcript.GetSession() == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "A transcript has no session, so nothing was imported.")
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

// saveRefusal returns the sentence that refuses request when its options do not fit together, or "" when they do. An empty format is
// Markdown.
func saveRefusal(request *sessionsv1.SaveRequest) string {
	format := cmp.Or(strings.TrimSpace(request.GetFormat()), export.FormatMD)
	page := format == export.FormatMD || format == export.FormatQMD
	switch {
	case !slices.Contains(export.Formats, format):
		return "Export format " + strs.Typed(format) + " is not known. Choose " + strs.Or(export.Formats) + "."
	case request.GetUpload() && format != export.FormatTrace && format != export.FormatTrajectory:
		return "Only the trace and trajectory formats upload to Hugging Face. Choose one of them to upload."
	case request.GetPrompts() && format != export.FormatMD && format != export.FormatJSONL:
		return "Only the md and jsonl formats save just the messages a person wrote. Choose one of them for prompts."
	case request.GetDeleteAfter() && (!page || strings.TrimSpace(request.GetSession()) == ""):
		return "To delete a session after saving it, name one session and choose the md or qmd format."
	case request.GetKeepToken() && strings.TrimSpace(request.GetToken()) == "":
		return "Give the Hugging Face token to keep in token."
	}
	return ""
}

// Save streams session export progress, the files an export returns to the client, or dry-run matches for the requested profile.
func (s *service) Save(ctx context.Context, request *sessionsv1.SaveRequest, stream sessionsv1connect.SessionServiceSaveServerStream) error {
	return s.save(ctx, request, stream.Send)
}

// save runs the export request asks for and hands each response to send, ending with a response marked done. A request whose options do
// not fit together, or that a caller on another computer may not make, is refused before anything runs.
func (s *service) save(ctx context.Context, request *sessionsv1.SaveRequest, send func(*sessionsv1.SaveResponse) error) error {
	if refusal := saveRefusal(request); refusal != "" {
		return invalid(refusal)
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	if f := request.GetFilter(); f != nil && f.GetProfile() != "" {
		if _, err := s.profileConfig(ctx, f.GetProfile()); err != nil {
			return err
		}
	}
	if !server.Here(ctx) && !request.GetUpload() && !request.GetDryRun() {
		out := strings.TrimSpace(request.GetOutput())
		if strings.TrimSpace(request.GetBase()) != "" || (out != "" && out != "-") {
			return connect.NewError(connect.CodePermissionDenied, "A client on another computer gets the files of an export with output "+
				"\"-\", or saves them in the profile's exports folder by leaving output empty.")
		}
	}
	store, err := s.store()
	if err != nil {
		return err
	}
	if request.GetKeepToken() {
		if err := cfg.SaveEnv(export.TokenVariables[0], strings.TrimSpace(request.GetToken())); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, "The Hugging Face token could not be kept in the profile's keys file, so "+
				"nothing was uploaded. "+strs.Full(err.Error()))
		}
	}
	r := export.Request{Format: cmp.Or(strings.TrimSpace(request.GetFormat()), export.FormatMD), Filter: request.GetFilter(),
		Profile: cfg.Profile(), Prompts: request.GetPrompts(),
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
	out := &saving{send: send}
	err = export.Run(ctx, s, r, out)
	if out.err != nil {
		return out.err
	}
	if err != nil {
		return send(&sessionsv1.SaveResponse{Line: strs.Sentence(rpcerr.Reason(ctx, err)), Done: true, Failed: true})
	}
	return send(&sessionsv1.SaveResponse{Done: true})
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
	if !server.Here(ctx) && !slices.ContainsFunc(s.sessions.Importers(), func(importer sessions.Importer) bool {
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
	return s.restore(ctx, request, stream.Send)
}

// restore imports the sessions of a JSONL export that the profile lacks, handing each progress response to send and ending with a
// response marked done. The export is a file on the server's computer (path) or one a client sent from its own computer (upload), which
// a restore that ended without a failure removes.
func (s *service) restore(ctx context.Context, request *sessionsv1.RestoreRequest, send func(*sessionsv1.RestoreResponse) error) error {
	target, upload := strings.TrimSpace(request.GetPath()), strings.TrimSpace(request.GetUpload())
	if upload != "" {
		if err := mayUpload(ctx); err != nil {
			return err
		}
	} else if _, ticketed := server.Granted(ctx); ticketed && !server.Here(ctx) {
		return connect.NewError(connect.CodePermissionDenied,
			"Restoring a backup from a file on the server is allowed only from the server's computer. Upload the file from your icebath "+
				"client and restore the upload instead.")
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	profile := cfg.Profile()
	// shown names the export in what the restore says, and named in its first status.
	var path, shown, named string
	switch {
	case target != "" && upload != "":
		return connect.NewError(connect.CodeInvalidArgument, "Name the JSONL export file to restore or an upload, not both.")
	case upload != "":
		if path, err = s.sessions.Uploaded(upload); err != nil {
			return uploadRefusal(err)
		}
		shown, named = "the upload "+upload, "the upload "+upload
	case target == "":
		return connect.NewError(connect.CodeInvalidArgument, "Provide the JSONL backup file path to restore, or an upload.")
	default:
		path = filepath.Clean(fsx.ExpandHome(target))
		if !server.Here(ctx) {
			allowed := fsx.Resolved(export.Exports(cfg.ProfileDir(profile)))
			resolved := fsx.Resolved(path)
			if allowed == "" || !fsx.Within(resolved, allowed) {
				return connect.NewError(connect.CodePermissionDenied,
					"Restoring from another computer works only for backups in this profile's exports folder. Upload the file from your "+
						"icebath client and restore the upload instead.")
			}
			path = resolved
		}
		shown, named = path, filepath.Base(path)
	}
	store, err := s.store()
	if err != nil {
		return err
	}
	fail := func(text string) error {
		return send(&sessionsv1.RestoreResponse{Line: text, Done: true, Failed: true})
	}
	if err := send(&sessionsv1.RestoreResponse{Status: "Reading " + named}); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return fail("Cannot read " + shown + ". " + strs.Sentence(err.Error()))
	}
	defer file.Close()
	// used removes the upload a restore that ended without a failure read. The file is closed first, since a file still open cannot be
	// removed on every system.
	used := func() {
		if upload != "" {
			file.Close()
			s.sessions.Discard(upload)
		}
	}
	info, err := file.Stat()
	if err != nil {
		return fail("Cannot read " + shown + ". " + strs.Sentence(err.Error()))
	}
	backup, err := export.ReadBackup(file, info.Size())
	if err != nil {
		return fail("Cannot read " + shown + ". " + strs.Sentence(err.Error()))
	}
	if problems := backup.Problems; len(problems) > 0 {
		for _, problem := range problems {
			if err := send(&sessionsv1.RestoreResponse{Line: problem.String(), Tone: sessionsv1.Tone_TONE_WARN}); err != nil {
				return err
			}
		}
		if len(problems) == 1 {
			return fail("Restore aborted: 1 line in " + shown + " is invalid. Fix or remove it and try again.")
		}
		return fail("Restore aborted: " + strs.Count(len(problems), "line") + " in " + shown + " are invalid. " +
			"Fix or remove them and try again.")
	}
	total := backup.Sessions()
	if total == 0 {
		used()
		return send(&sessionsv1.RestoreResponse{Line: shown + " contains no sessions.", Tone: sessionsv1.Tone_TONE_WARN, Done: true})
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
		if sent = send(&sessionsv1.RestoreResponse{Status: status}); sent != nil {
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
		if err := send(&sessionsv1.RestoreResponse{Line: line, Tone: tone}); err != nil {
			return err
		}
	}
	used()
	return send(&sessionsv1.RestoreResponse{Done: true})
}

// mayUpload refuses a connection that may not restore an upload: a ticketed one that is not a window on the server's computer reaching
// every profile, such as one an agent holds or one held to a single profile.
func mayUpload(ctx context.Context) error {
	if _, ticketed := server.Granted(ctx); ticketed && !server.Here(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "Sessions are restored from an upload only by a window on the server's "+
			"computer that reaches every profile, or over the server password, so this connection cannot send or restore one.")
	}
	return nil
}

// Upload stores a JSONL session export a client sends in a client stream for a later Restore, which names it by the upload the answer
// gives.
func (s *service) Upload(ctx context.Context, stream sessionsv1connect.SessionServiceUploadServerStream) (*sessionsv1.UploadResponse,
	error) {
	if err := mayUpload(ctx); err != nil {
		return nil, err
	}
	stored, err := s.sessions.Upload(func() ([]byte, error) {
		part, err := stream.Receive()
		if err != nil {
			return nil, err
		}
		return part.GetChunk(), nil
	})
	if err != nil {
		return nil, uploadRefusal(err)
	}
	return uploadedAs(stored), nil
}

// UploadPart stores one part of a JSONL session export a client sends in unary calls.
func (s *service) UploadPart(ctx context.Context, request *sessionsv1.UploadPartRequest) (*sessionsv1.UploadResponse, error) {
	if err := mayUpload(ctx); err != nil {
		return nil, err
	}
	stored, err := s.sessions.UploadPart(strings.TrimSpace(request.GetUpload()), request.GetOffset(), request.GetChunk(),
		request.GetLast())
	if err != nil {
		return nil, uploadRefusal(err)
	}
	return uploadedAs(stored), nil
}

// uploadedAs converts what an upload stored to its answer.
func uploadedAs(stored sessions.Uploaded) *sessionsv1.UploadResponse {
	return &sessionsv1.UploadResponse{Upload: stored.ID, Size: stored.Size, Sha256: stored.SHA256, Expires: stored.Expires.Unix()}
}

// uploadRefusal maps an upload a client sent wrongly to InvalidArgument and one that is gone to NotFound, each with its sentence, and any
// other failure as failure does.
func uploadRefusal(err error) error {
	if refused, ok := errors.AsType[*sessions.UploadError](err); ok {
		if refused.Gone {
			return connect.NewError(connect.CodeNotFound, refused.Error())
		}
		return connect.NewError(connect.CodeInvalidArgument, refused.Error())
	}
	return failure(err)
}

// saving adapts export.Out to SaveResponse messages handed to send, latching the first send error.
type saving struct {
	send func(*sessionsv1.SaveResponse) error
	err  error
}

func (o *saving) sent(response *sessionsv1.SaveResponse) error {
	if o.err == nil {
		o.err = o.send(response)
	}
	return o.err
}

func (o *saving) Line(text string, said sessions.Tone) {
	o.sent(&sessionsv1.SaveResponse{Line: text, Tone: tone(said)})
}

// Print sends the file named name to the client in data responses of at most saveChunk bytes, each naming the file, then one response
// with no data that names it with its size and SHA-256, which marks it complete. An empty file is that last response alone.
func (o *saving) Print(name string, data []byte) error {
	for start := 0; start < len(data); start += saveChunk {
		if err := o.sent(&sessionsv1.SaveResponse{Data: data[start:min(start+saveChunk, len(data))], File: name}); err != nil {
			return err
		}
	}
	sum := sha256.Sum256(data)
	return o.sent(&sessionsv1.SaveResponse{File: name, Size: int64(len(data)), Sha256: hex.EncodeToString(sum[:])})
}

func (o *saving) Preview(_ *sessionsv1.Filter, matches []*sessionsv1.Session) {
	if len(matches) == 0 {
		o.sent(&sessionsv1.SaveResponse{Line: "No session matches, so nothing would be saved."})
		return
	}
	o.sent(&sessionsv1.SaveResponse{Matches: matches})
}
