package server

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Bytes of a printed export each message of a save carries at most
const saveChunk = 1 << 20

// Days insights read when the request names none
const insightDays = 30

// Conversations of another agent a listing of them holds when the request names no limit
const importable = 50

// Sessions of a backup a restore stores at a time
const restoreBatch = 20

type service struct {
	config   *config.Config
	sessions *sessions.Sessions
	prompts  *prompt.Prompt
	// Tools whose definitions head the trajectory of a session
	tools *tools.Registry
	// One watch of each store that every watcher of its sessions shares
	watching sync.Mutex
	hubs     map[sessions.Store]*hub
}

func Register(host *server.Server, cfg *config.Config, s *sessions.Sessions, prompts *prompt.Prompt, toolset *tools.Registry) {
	host.Register(&service{config: cfg, sessions: s, prompts: prompts, tools: toolset, hubs: map[sessions.Store]*hub{}})
}

func (s *service) Mount(services *connect.Server) {
	sessionsv1connect.RegisterSessionServiceHandler(services, s)
}

func (s *service) store() (sessions.Store, error) {
	return s.sessions.Current()
}

// Error a caller reads: a refusal of the store as a failed precondition rather than an internal error, and one because other processes hold
// the store as aborted, which a caller may go past with force
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if _, ok := errors.AsType[*sessions.HeldError](err); ok {
		return connect.NewError(connect.CodeAborted, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Name of the profile a request names, the one in use when it names none. Not found for one that is not there
func (s *service) profile(ctx context.Context, name string) (string, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return "", err
	}
	return cfg.Profile(), nil
}

// Session of the id when it runs on the profile named, otherwise on the one in use. One of another profile is not found, the same as an id
// of no session, so a request never learns that it is there
func (s *service) own(ctx context.Context, store sessions.Store, name, id string) (*sessionsv1.Session, error) {
	profile, err := s.profile(ctx, name)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, failure(err)
	}
	if session.GetProfile() != profile {
		return nil, sessions.ErrNotFound
	}
	return session, nil
}

// Session of the profile named, otherwise of the one in use, that a ref names: its id, the start of one or its title. A ref of a session of
// another profile matches nothing
func (s *service) resolved(ctx context.Context, store sessions.Store, name, ref string) (*sessionsv1.Session, error) {
	profile, err := s.profile(ctx, name)
	if err != nil {
		return nil, err
	}
	session, err := store.Resolve(ctx, profile, ref)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, "No session of "+profile+" matches “"+strings.TrimSpace(ref)+"”. Your sessions are in /sessions.")
	}
	return session, failure(err)
}

// Copy of the filter that takes the sessions of the profile it names, the one in use when it names none
func (s *service) scoped(ctx context.Context, filter *sessionsv1.Filter) (*sessionsv1.Filter, error) {
	profile, err := s.profile(ctx, filter.GetProfile())
	if err != nil {
		return nil, err
	}
	copied := &sessionsv1.Filter{}
	if filter != nil {
		copied = proto.Clone(filter).(*sessionsv1.Filter)
	}
	copied.Profile = profile
	return copied, nil
}

func (s *service) Create(ctx context.Context, request *sessionsv1.CreateRequest) (*sessionsv1.CreateResponse, error) {
	if !filepath.IsAbs(request.GetDirectory()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A new session's folder must be an absolute path, such as /home/you/project.")
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// A session comes only from one of its own profile, as a fork or spawned from it
	if parent := request.GetParentId(); parent != "" {
		if _, err := s.own(ctx, store, profile, parent); err != nil {
			return nil, err
		}
		if relation := request.GetRelation(); relation != sessions.RelationFork && relation != sessions.RelationSpawned {
			return nil, connect.NewError(connect.CodeInvalidArgument, "A session made from another is a fork or spawned from it.")
		}
	}
	// A session a window started to run without asking runs so, kept as its own
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: request.GetDirectory(), Profile: profile, Source: request.GetSource(),
		Title: request.GetTitle(), ParentId: request.GetParentId(), Relation: request.GetRelation(), Yolo: server.Yolo(ctx)})
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// Sessions of the profile the filter names, otherwise of the window's, otherwise of the one in use, ids of another profile's matching none
func (s *service) List(ctx context.Context, request *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	list, more, err := store.List(ctx, filter)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.ListResponse{Sessions: list, More: more}, nil
}

func (s *service) Get(ctx context.Context, request *sessionsv1.GetRequest) (*sessionsv1.GetResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	messages, err := store.Messages(ctx, request.GetId(), sessions.Display)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.GetResponse{Session: session, Messages: messages}, nil
}

func (s *service) Resolve(ctx context.Context, request *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetRef())
	if err != nil {
		return nil, err
	}
	if request.GetTip() {
		tip, err := store.Tip(ctx, session.GetId())
		if err != nil {
			return nil, failure(err)
		}
		if tip != session.GetId() {
			if session, err = store.Get(ctx, tip); err != nil {
				return nil, failure(err)
			}
		}
	}
	return &sessionsv1.ResolveResponse{Session: session}, nil
}

func (s *service) Rename(ctx context.Context, request *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	title, err := store.SetTitle(ctx, request.GetId(), request.GetTitle(), sessions.TitleUser)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.RenameResponse{Title: title}, nil
}

func (s *service) Delete(ctx context.Context, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	ids, err := store.Delete(ctx, request.GetId())
	if err != nil {
		return nil, failure(err)
	}
	for _, id := range ids {
		s.sessions.Release(ctx, id)
	}
	return &sessionsv1.DeleteResponse{Ids: ids}, nil
}

func (s *service) Mark(ctx context.Context, request *sessionsv1.MarkRequest) (*sessionsv1.MarkResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	session, err := store.Mark(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.MarkResponse{Session: session}, nil
}

func (s *service) Branch(ctx context.Context, request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	session, err := store.Branch(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.BranchResponse{Session: session}, nil
}

func (s *service) Search(ctx context.Context, request *sessionsv1.SearchRequest) (*sessionsv1.SearchResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.SearchRequest)
	request.Profile = profile
	hits, err := store.Search(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.SearchResponse{Hits: hits, Profile: profile}, nil
}

func (s *service) Prompts(ctx context.Context, request *sessionsv1.PromptsRequest) (*sessionsv1.PromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	prompts, err := store.Prompts(ctx, request.GetId(), cmp.Or(int(request.GetLimit()), 50))
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.PromptsResponse{Prompts: prompts}, nil
}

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
	// A session too long to build in memory is refused from its count, before any of it is read
	if capped {
		listed, _, err := sessions.ListBare(ctx, store, request.GetFilter())
		if err != nil {
			return nil, failure(err)
		}
		for _, session := range listed {
			if session.GetMessages() > limit {
				return nil, failure(sessions.TooLarge(session.GetId(), limit))
			}
		}
	}
	transcripts, err := store.Export(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	if capped {
		for _, transcript := range transcripts {
			if int64(len(transcript.GetMessages())) > limit {
				return nil, failure(sessions.TooLarge(transcript.GetSession().GetId(), limit))
			}
		}
	}
	return &sessionsv1.ExportResponse{Transcripts: transcripts}, nil
}

func (s *service) Import(ctx context.Context, request *sessionsv1.ImportRequest) (*sessionsv1.ImportResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	var transcripts []*sessionsv1.Transcript
	var existing []string
	// Stored sessions of each profile and source the transcripts are of, listed and indexed by where they were imported from once for all of them
	kept := map[[2]string]*sessions.Held{}
	for _, transcript := range request.GetTranscripts() {
		if transcript.GetSession() == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The transcript has no session, so nothing was imported.")
		}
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
		// Each transcript names its profile already, as the loop above set it
		if response, err = store.Import(ctx, "", transcripts); err != nil {
			return nil, failure(err)
		}
	}
	response.Existing = existing
	return response, nil
}

// Stored session of the transcript's profile that holds the session of another agent it imports, imported before. false for none, or for a
// transcript of no other agent. The stored sessions of a profile and source are listed the first time a transcript of them asks, none read
// for its preview, and kept by them for the rest of the import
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

// Writes the sessions the request asks for on the server, from the store of the profile it names, telling each line as it goes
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
	// An output that is no full path goes under the folder of the session named, otherwise the folder the request names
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
		return stream.Send(&sessionsv1.SaveResponse{Line: strs.Sentence(tui.Reason(err)), Done: true, Failed: true})
	}
	return stream.Send(&sessionsv1.SaveResponse{Done: true})
}

// Every importer the plugins offer, with the folder each reads on this computer for the profile named, otherwise the terminal's, otherwise
// the one in use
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

// An importer as a person of the profile picks it
func described(importer sessions.Importer, cfg *config.Config) *sessionsv1.Importer {
	return &sessionsv1.Importer{Name: importer.Name, Title: importer.Title, Folder: importer.Root(cfg.Getenv)}
}

// Conversations of the importer in the folder it reads for the profile named, otherwise the terminal's, otherwise the one in use
func (s *service) Importable(ctx context.Context, request *sessionsv1.ImportableRequest) (*sessionsv1.ImportableResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	importer, ok := s.sessions.Importer(request.GetImporter())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "icebath imports no agent named "+request.GetImporter()+".")
	}
	root := importer.Root(cfg.Getenv)
	response := &sessionsv1.ImportableResponse{Folder: root}
	for _, f := range importer.Discover(root, cmp.Or(int(request.GetLimit()), importable)) {
		response.Sessions = append(response.Sessions, &sessionsv1.Importable{Path: f.Path, Title: f.Title, Directory: f.Directory,
			Modified: timestamppb.New(f.Modified), Messages: int32(f.Turns())})
	}
	return response, nil
}

// Imports the conversation in the file with the importer named, otherwise the one its path names, otherwise lists the importers to pick
// from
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
			return nil, connect.NewError(connect.CodeNotFound, "icebath imports no agent named "+name+".")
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

// Reads the JSONL export and stores, a batch at a time into the profile named, the sessions of it the store does not hold yet
func (s *service) Restore(ctx context.Context, request *sessionsv1.RestoreRequest, stream sessionsv1connect.SessionServiceRestoreServerStream) error {
	profile, err := s.profile(ctx, request.GetProfile())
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
	data, err := os.ReadFile(path)
	if err != nil {
		return fail("The file " + path + " can't be read. " + strs.Sentence(err.Error()))
	}
	transcripts, err := export.Restore(data)
	if err != nil {
		return fail(err.Error())
	}
	if len(transcripts) == 0 {
		return stream.Send(&sessionsv1.RestoreResponse{Line: path + " has no sessions.", Tone: sessionsv1.Tone_TONE_WARN, Done: true})
	}
	restored, there := 0, 0
	for start := 0; start < len(transcripts); start += restoreBatch {
		batch := transcripts[start:min(start+restoreBatch, len(transcripts))]
		for _, t := range batch {
			t.Session.Profile = profile
		}
		status := "Restoring " + strs.Number(float64(start+len(batch))) + " of " + strs.Count(len(transcripts), "session")
		if err := stream.Send(&sessionsv1.RestoreResponse{Status: status}); err != nil {
			return err
		}
		response, err := s.Import(ctx, &sessionsv1.ImportRequest{Transcripts: batch})
		if err != nil {
			return fail(strs.Sentence(tui.Reason(err)))
		}
		restored, there = restored+len(response.GetIds()), there+len(response.GetSkipped())
	}
	if err := stream.Send(&sessionsv1.RestoreResponse{Line: "Restored " + strs.Count(restored, "session") + " into " + profile + ".",
		Tone: sessionsv1.Tone_TONE_GOOD}); err != nil {
		return err
	}
	switch {
	case there == 1:
		err = stream.Send(&sessionsv1.RestoreResponse{Line: "  1 session already existed and was not changed."})
	case there > 1:
		err = stream.Send(&sessionsv1.RestoreResponse{Line: "  " + strs.Count(there, "session") + " already existed and were not changed."})
	}
	if err != nil {
		return err
	}
	return stream.Send(&sessionsv1.RestoreResponse{Done: true})
}

// Where a save on the server reports: each line, printed bytes and the sessions of a dry run sent down the stream, the first failure to send
// kept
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

// Tone of a line of a task as the stream carries it
func tone(said sessions.Tone) sessionsv1.Tone {
	switch said {
	case sessions.ToneGood:
		return sessionsv1.Tone_TONE_GOOD
	case sessions.ToneWarn:
		return sessionsv1.Tone_TONE_WARN
	case sessions.ToneBad:
		return sessionsv1.Tone_TONE_BAD
	}
	return sessionsv1.Tone_TONE_UNSPECIFIED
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

func (s *service) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.PruneRequest)
	request.Filter = filter
	response, err := store.Prune(ctx, request)
	if err == nil && !request.GetDryRun() {
		for _, session := range response.GetSessions() {
			s.sessions.Release(ctx, session.GetId())
		}
	}
	return response, failure(err)
}

func (s *service) Archive(ctx context.Context, request *sessionsv1.ArchiveRequest) (*sessionsv1.ArchiveResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	// An archive that takes the sessions a live process runs takes those this server runs: one another window holds is not marked from
	// under that window, so the rest are named
	if filter.GetIncludeOwned() && !request.GetDryRun() {
		planned, err := store.Archive(ctx, filter, true)
		if err != nil {
			return nil, failure(err)
		}
		var ids []string
		for _, session := range planned.GetSessions() {
			if s.sessions.Guard(ctx, session.GetId()) == nil {
				ids = append(ids, session.GetId())
			}
		}
		if len(ids) == 0 {
			planned.Sessions = nil
			return planned, nil
		}
		filter = proto.Clone(filter).(*sessionsv1.Filter)
		filter.Ids = ids
	}
	response, err := store.Archive(ctx, filter, request.GetDryRun())
	return response, failure(err)
}

func (s *service) Stats(ctx context.Context, request *sessionsv1.StatsRequest) (*sessionsv1.StatsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	response, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return nil, failure(err)
	}
	response.Profile, response.Exports = cfg.Profile(), export.Exports(cfg.ProfileDir(cfg.Profile()))
	return response, nil
}

func (s *service) Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, stream sessionsv1connect.SessionServiceMaintainServerStream) error {
	store, err := s.store()
	if err != nil {
		return err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	request = proto.Clone(request).(*sessionsv1.MaintainRequest)
	request.Profile = profile
	var sendErr error
	err = store.Maintain(ctx, request, func(line string, said sessions.Tone) {
		if sendErr == nil {
			sendErr = stream.Send(&sessionsv1.MaintainResponse{Line: line, Tone: tone(said)})
		}
	})
	if sendErr != nil {
		return sendErr
	}
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		return stream.Send(&sessionsv1.MaintainResponse{Line: unneeded.Text, Tone: sessionsv1.Tone_TONE_GOOD, Done: true, Unneeded: true})
	}
	if err != nil {
		_, held := errors.AsType[*sessions.HeldError](err)
		return stream.Send(&sessionsv1.MaintainResponse{Line: tui.Reason(err), Done: true, Failed: true, Held: held})
	}
	return stream.Send(&sessionsv1.MaintainResponse{Done: true})
}

func (s *service) RefreshPrompts(ctx context.Context, request *sessionsv1.RefreshPromptsRequest) (*sessionsv1.RefreshPromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	id := request.GetSessionId()
	if id == "" {
		// Each session of the profile reads the count the refresh moved on its next turn, so the agent is told of none of them
		held, err := store.RefreshProfile(ctx, profile)
		if err != nil {
			return nil, failure(err)
		}
		return &sessionsv1.RefreshPromptsResponse{Sessions: held}, nil
	}
	session, err := s.resolved(ctx, store, profile, id)
	if err != nil {
		return nil, err
	}
	id = session.GetId()
	held, err := store.RefreshPrompts(ctx, id)
	if err != nil {
		return nil, failure(err)
	}
	if err := s.prompts.Refresh(ctx, cfg, id); err != nil && !errors.Is(err, prompt.ErrNoKeeper) {
		return nil, failure(err)
	}
	return &sessionsv1.RefreshPromptsResponse{SessionId: id, Sessions: held}, nil
}

func (s *service) RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest) (*sessionsv1.RepairPromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	request = proto.Clone(request).(*sessionsv1.RepairPromptsRequest)
	request.Profile = profile
	if id := request.GetSessionId(); id != "" {
		session, err := s.resolved(ctx, store, profile, id)
		if err != nil {
			return nil, err
		}
		request.SessionId = session.GetId()
	}
	response, err := store.RepairPrompts(ctx, request, func(tools []string) []string { return s.guidance(ctx, cfg, tools) })
	return response, failure(err)
}

// Sections of the system prompt the tools bring to a session of the profile: those a prompt built with them has and one built without them
// lacks
func (s *service) guidance(ctx context.Context, cfg *config.Config, tools []string) []string {
	without, err := s.prompts.Sections(ctx, &prompt.Env{Config: cfg})
	if err != nil {
		return nil
	}
	with, err := s.prompts.Sections(ctx, &prompt.Env{Config: cfg, Tools: tools})
	if err != nil {
		return nil
	}
	var out []string
	for _, section := range with {
		text := strings.TrimSpace(section.Text)
		if text != "" && !slices.ContainsFunc(without, func(other prompt.Section) bool { return strings.TrimSpace(other.Text) == text }) {
			out = append(out, text)
		}
	}
	return out
}

func (s *service) Lost(ctx context.Context, request *sessionsv1.LostRequest) (*sessionsv1.LostResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	pending, err := store.Pending(ctx, session.GetId())
	if err != nil {
		return nil, failure(err)
	}
	response := &sessionsv1.LostResponse{SessionId: session.GetId()}
	for _, admission := range pending {
		if admission.GetStatus() == "unknown" {
			response.Admissions = append(response.Admissions, admission)
		}
	}
	return response, nil
}

func (s *service) Discard(ctx context.Context, request *sessionsv1.DiscardRequest) (*sessionsv1.DiscardResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, session.GetId()); err != nil {
		return nil, err
	}
	discarded, err := store.Discard(ctx, session.GetId(), request.GetAdmissions())
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.DiscardResponse{SessionId: session.GetId(), Discarded: discarded}, nil
}

// What there is to tell the terminal or the command that the terminal has not read yet: what every profile is told and what the profile
// named, otherwise the terminal's, is, never another profile's. Each terminal reads each notice once. A command, which names no terminal,
// reads them all
func (s *service) Notices(ctx context.Context, request *sessionsv1.NoticesRequest) (*sessionsv1.NoticesResponse, error) {
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &sessionsv1.NoticesResponse{Notices: s.sessions.Read(profile, server.WindowID(ctx))}, nil
}

// What the sessions of the profile named, otherwise of the one in use, came to over the days asked for, those of the place asked for alone
func (s *service) Insights(ctx context.Context, request *sessionsv1.InsightsRequest) (*sessionsv1.InsightsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	report, err := s.sessions.Insights(ctx, store, cfg, cmp.Or(int(request.GetDays()), insightDays), strings.TrimSpace(request.GetSource()))
	if err != nil {
		return nil, failure(err)
	}
	return insighted(cfg.Profile(), report), nil
}

// Tells the watcher of the changes of the sessions of its window's profile, otherwise of the one in use, and of changes that may be of any
func (s *service) Watch(ctx context.Context, _ *sessionsv1.WatchRequest, stream sessionsv1connect.SessionServiceWatchServerStream) error {
	store, err := s.store()
	if err != nil {
		return err
	}
	profile, err := s.profile(ctx, "")
	if err != nil {
		return err
	}
	changes, leave := s.join(store, profile)
	defer leave()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ids := <-changes:
			if err := stream.Send(&sessionsv1.WatchResponse{Ids: ids}); err != nil {
				return err
			}
		}
	}
}

// Changes of the sessions a buffered watcher holds, as many as a watch of the store itself, before they fold into one of every session
const watchBuffer = 64

// One watch of a store that every watcher of it shares, each change read once for all of them however many watch
type hub struct {
	watchers map[*watcher]struct{}
	stop     func()
}

// A watcher of the sessions of a profile and the changes waiting for it
type watcher struct {
	profile string
	changes chan []string
}

// Adds a watcher of the profile's sessions to the one watch of the store, made for the first: the changes it hears of, and how it leaves,
// the watch of the store ending with the last to leave
func (s *service) join(store sessions.Store, profile string) (<-chan []string, func()) {
	s.watching.Lock()
	defer s.watching.Unlock()
	h := s.hubs[store]
	if h == nil {
		changes, stop := store.Subscribe()
		ctx, cancel := context.WithCancel(context.Background())
		h = &hub{watchers: map[*watcher]struct{}{}, stop: func() {
			stop()
			cancel()
		}}
		s.hubs[store] = h
		go s.relay(ctx, store, h, changes)
	}
	w := &watcher{profile: profile, changes: make(chan []string, watchBuffer)}
	h.watchers[w] = struct{}{}
	return w.changes, func() {
		s.watching.Lock()
		defer s.watching.Unlock()
		delete(h.watchers, w)
		if len(h.watchers) == 0 {
			h.stop()
			delete(s.hubs, store)
		}
	}
}

// Hands each change of the store to every watcher of it it is of, reading each session it names once for all of them, until the last
// watcher leaves. A watcher whose changes are not taken in time misses one, as a watch of the store itself does
func (s *service) relay(ctx context.Context, store sessions.Store, h *hub, changes <-chan []string) {
	for {
		select {
		case <-ctx.Done():
			return
		case ids := <-changes:
			owners := owned(ctx, store, ids)
			s.watching.Lock()
			for w := range h.watchers {
				heard, ours := watched(ids, owners, w.profile)
				if !ours {
					continue
				}
				select {
				case w.changes <- heard:
					continue
				default:
				}
				// A watcher that fell behind is told that anything may have changed in place of what it has yet to read
				for drained := false; !drained; {
					select {
					case <-w.changes:
					default:
						drained = true
					}
				}
				select {
				case w.changes <- nil:
				default:
				}
			}
			s.watching.Unlock()
		}
	}
}

// Profile a session a change names runs on, read once for every watcher, or that it could not be read, as one that is gone can't
type owner struct {
	profile string
	read    bool
}

// Profile of each session a change names
func owned(ctx context.Context, store sessions.Store, ids []string) []owner {
	owners := make([]owner, len(ids))
	for i, id := range ids {
		if session, err := store.Get(ctx, id); err == nil {
			owners[i] = owner{profile: session.GetProfile(), read: true}
		}
	}
	return owners
}

// Of the sessions a change names, those a watcher of the profile hears of: its own, and those gone, which may have been. false when every
// one is of another profile. A change that names none may be of any session, so it is told as it is
func watched(ids []string, owners []owner, profile string) ([]string, bool) {
	if len(ids) == 0 {
		return nil, true
	}
	var out []string
	for i, id := range ids {
		if !owners[i].read || owners[i].profile == profile {
			out = append(out, id)
		}
	}
	return out, len(out) > 0
}
