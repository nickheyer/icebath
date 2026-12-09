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

// saveChunk caps how many printed bytes one save message carries.
const saveChunk = 1 << 20

// restoreBatch is how many sessions a restore imports at a time, more when a compression chain runs past the batch, since a batch takes a
// chain whole.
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
	// A session too long to build in memory is refused from its count, before any of it is read. The refusal carries its own service
	// error, so it goes back unchanged
	if capped {
		listed, _, err := sessions.ListBare(ctx, store, request.GetFilter())
		if err != nil {
			return nil, failure(err)
		}
		for _, session := range listed {
			if session.GetMessages() > limit {
				return nil, sessions.TooLarge(session.GetId(), session.GetMessages(), limit)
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

// Import stores the transcripts as sessions, each in the profile it names or in the profile in use. The whole import is checked before
// anything is written, as one import payload: more than sessions.ImportMaxSessions transcripts, or any transcript the payload checks
// refuse, refuses the import with an invalid argument error whose sessionsv1.ImportErrors detail names every refused transcript. With
// once set, a conversation of another agent that its profile already has is left out and named in existing.
func (s *service) Import(ctx context.Context, request *sessionsv1.ImportRequest) (*sessionsv1.ImportResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	for _, transcript := range request.GetTranscripts() {
		if transcript.GetSession() == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The transcript has no session, so nothing was imported.")
		}
	}
	if err := export.Check(request.GetTranscripts()); err != nil {
		return nil, err
	}
	var transcripts []*sessionsv1.Transcript
	var existing []string
	// kept caches the stored sessions per profile and source, indexed by import origin, so each pair is listed once per import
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
		// The loop above set the profile on every transcript, so the default profile given to the store is empty
		if response, err = store.Import(ctx, "", transcripts); err != nil {
			return nil, failure(err)
		}
		// The checkpoints of a provider's own compaction that a newer live reply shadows are shed once every row of the import is in
		export.ShedImported(ctx, store, s.transports, response.GetIds())
	}
	// The store finds the conversations of other agents that another import stored while this one ran, in the same write as the import
	response.Existing = append(existing, response.GetExisting()...)
	return response, nil
}

// held returns the stored session id in the transcript's profile that an earlier import made from the same conversation, and true when
// there is one. A transcript that did not come from another agent gives false. The stored sessions for each profile and source are
// listed once, the first time a transcript needs them, without their previews, and cached in kept for the rest of the import.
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

// Save exports the sessions the request asks for, from the request's profile: to files on the server, down the stream when the
// output is -, or to Hugging Face. It streams each line the export reports, and a failure ends the stream with a line in the
// request's language.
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
	// A relative output path goes under the named session's working folder, otherwise under the base folder in the request
	if output := fsx.ExpandHome(r.Output); output != "" && output != "-" && !filepath.IsAbs(output) {
		if base == "" {
			return connect.NewError(connect.CodeInvalidArgument, "Give the file's absolute path, because the session has no working folder.")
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

// Importers lists every importer the plugins offer, each with the folder it reads on this computer for the requested profile, or for the
// profile in use when the request leaves the profile empty.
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

// described turns an importer into the choice a user picks from, with the folder it reads for the profile.
func described(importer sessions.Importer, cfg *config.Config) *sessionsv1.Importer {
	return &sessionsv1.Importer{Name: importer.Name, Title: importer.Title, Folder: importer.Root(cfg.Getenv)}
}

// Importable lists the conversations the named importer finds in the folder it reads for the requested profile, or for the profile in
// use when the request leaves the profile empty.
func (s *service) Importable(ctx context.Context, request *sessionsv1.ImportableRequest) (*sessionsv1.ImportableResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, ok := s.sessions.Importer(request.GetImporter())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "icebath does not import sessions from an agent named "+request.GetImporter()+".")
	}
	root := importer.Root(cfg.Getenv)
	response := &sessionsv1.ImportableResponse{Folder: root}
	for _, f := range importer.Discover(root, int(request.GetLimit())) {
		response.Sessions = append(response.Sessions, &sessionsv1.Importable{Path: f.Path, Title: f.Title, Directory: f.Directory,
			Modified: timestamppb.New(f.Modified), Messages: int32(f.Turns())})
	}
	return response, nil
}

// Adopt imports the conversation in the file with the named importer, or with the one importer that claims the path. When several
// importers claim it, it lists them to choose from, and when no importer claims it, it lists every importer.
func (s *service) Adopt(ctx context.Context, request *sessionsv1.AdoptRequest) (*sessionsv1.AdoptResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	path := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(request.GetPath())))
	if !fsx.IsFile(path) {
		return nil, connect.NewError(connect.CodeNotFound, "There is no file at "+request.GetPath()+".")
	}
	claimed := s.sessions.Claim(path, cfg.Getenv)
	if name := request.GetImporter(); name != "" {
		importer, ok := s.sessions.Importer(name)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "icebath does not import sessions from an agent named "+name+".")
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
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The file "+path+" can't be read. "+strs.Sentence(err.Error()))
	}
	if f.Turns() == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, path+" has no messages between you and the agent.")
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
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The session was not imported.")
	}
	return response, nil
}

// Restore reads a JSONL backup and imports the sessions the store does not have yet into the requested profile, a batch at a time. The
// file is read a line at a time, twice, so it is never in memory whole. The first read checks every line as an import payload entry, each
// run of at most sessions.ImportMaxSessions lines one payload, and a line that can't be restored refuses the whole backup before anything
// is written: each such line is streamed as a warning that names it and why. The second read imports the sessions, each after the
// session it came from, with a compression chain in one batch. It streams its progress, and a failure ends the stream with a line in the
// request's language.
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
		return fail("The file " + path + " can't be read. " + strs.Sentence(err.Error()))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fail("The file " + path + " can't be read. " + strs.Sentence(err.Error()))
	}
	backup, err := export.ReadBackup(file, info.Size())
	if err != nil {
		return fail("The file " + path + " can't be read. " + strs.Sentence(err.Error()))
	}
	if problems := backup.Problems; len(problems) > 0 {
		for _, problem := range problems {
			if err := stream.Send(&sessionsv1.RestoreResponse{Line: problem.String(), Tone: sessionsv1.Tone_TONE_WARN}); err != nil {
				return err
			}
		}
		if len(problems) == 1 {
			return fail("Nothing was restored, because 1 line of " + path + " can't be restored as it is. Fix or remove it, then restore again.")
		}
		return fail("Nothing was restored, because " + strs.Count(len(problems), "line") + " of " + path + " can't be restored as they are. " +
			"Fix or remove them, then restore again.")
	}
	total := backup.Sessions()
	if total == 0 {
		return stream.Send(&sessionsv1.RestoreResponse{Line: path + " has no sessions.", Tone: sessionsv1.Tone_TONE_WARN, Done: true})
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
		lines = append(lines, "  1 session already existed and was not changed.")
	case there > 1:
		lines = append(lines, "  "+strs.Count(there, "session")+" already existed and were not changed.")
	}
	switch {
	case detached == 1:
		lines = append(lines, "  1 session was restored on its own, because the session it came from is in neither the backup nor "+profile+".")
	case detached > 1:
		lines = append(lines, "  "+strs.Count(detached, "session")+" were restored on their own, because the sessions they came from are in "+
			"neither the backup nor "+profile+".")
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

// saving is the export output of a save on the server. It sends each line, the printed bytes and the dry run preview down the stream, and
// keeps the first send failure.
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
		o.send(&sessionsv1.SaveResponse{Line: "No session matches, so nothing would be saved."})
		return
	}
	o.send(&sessionsv1.SaveResponse{Matches: matches})
}
