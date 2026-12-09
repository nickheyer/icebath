package server

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

const (
	// epochInstance names the changes this service commits under the epoch of this process, to a reader of the epochs
	epochInstance = "sessions"
	// epochTries is how many epochs a change is tried under when another begin of this process retires the one it ran under
	epochTries = 3
	// createSource is the surface a create names when it names none
	createSource = "tui"
)

// fenced runs a verb of the runtime authority under the live epoch of this process, begun when the process has none yet, and again under
// the next live epoch when another begin of this process retired the epoch the verb ran under.
func fenced[T any](ctx context.Context, store sessions.Store, verb func(epoch authority.Epoch) (T, error)) (T, error) {
	for tries := 1; ; tries++ {
		epochs := store.Epochs()
		epoch, ok, err := epochs.CurrentEpoch(ctx)
		if err == nil && !ok {
			epoch, err = epochs.BeginEpoch(ctx, epochInstance)
		}
		if err != nil {
			var none T
			return none, err
		}
		out, err := verb(epoch)
		if err == nil || tries >= epochTries || !errors.Is(err, fault.ErrStaleEpoch) {
			return out, err
		}
	}
}

// principal returns who sends the changes of this service: a window, an editor or a command client, each a local client of this process.
func (s *service) principal() authority.Principal {
	return authority.PrincipalLocal.With(s.sessions.Key())
}

// writer returns the writer of the receipted changes this service commits, under the principal of its local clients.
func (s *service) writer() Writer {
	return Writer{Principal: s.principal(), Sessions: &s.sessions.Registry}
}

// Writer commits the receipted changes of sessions for one sender, the verb layer that the session service and the HTTP API share. Principal
// is who the store keeps each receipt under, so the same change sent again by the same sender answers from its receipt. Sessions is the
// host of the sessions, which frees what a deleted session keeps outside the store. A Writer checks neither the profile of the session nor
// whether the request window may write it: its caller does both first.
type Writer struct {
	Principal authority.Principal
	Sessions  *sessions.Registry
}

// ownerRule returns the owner rule that the stored owner stamps of a change are read by: the owner of this computer's account, and the
// strict reading when the account can't be read.
func ownerRule() *authority.OwnerRule {
	subject, err := authority.HostOwner()
	if err != nil {
		return nil
	}
	return &authority.OwnerRule{HostSubject: subject}
}

// mutate commits one receipted change of the session through the runtime authority of the store. The request id is the one the client
// sent, else a new one, so a change sent without one commits once and is never answered from a receipt. The revision and the generation
// are the ones the client read, else those the session had when this request read it, and a generation is sent only when the client sent
// one or the operation must carry one.
func (w Writer) mutate(ctx context.Context, store sessions.Store, session *sessionsv1.Session, request string, revision, generation *int64,
	command authority.Command) (authority.Mutated, error) {
	expected := authority.Revision(session.GetRuntimeRevision())
	if revision != nil {
		expected = authority.Revision(*revision)
	}
	var turn *authority.Generation
	switch {
	case generation != nil:
		turn = new(authority.Generation(*generation))
	case authority.GenerationRequired(command.Operation()):
		turn = new(authority.Generation(session.GetRuntimeGeneration()))
	}
	mutation := authority.Mutation{MutationRequest: authority.MutationRequest{Principal: w.Principal, Session: session.GetId(),
		Request: authority.RequestID(request), Revision: expected, Generation: turn, Command: command}, Owner: ownerRule()}
	out, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Mutated, error) {
		return store.Runtime().Mutate(ctx, epoch, mutation)
	})
	return out, failure(err)
}

// Create makes a session in the requested profile. A create that carries a request id or the environment of its client reserves a local
// conversation with a receipt: its id derives from the request id, its frozen policy keeps the create request and the client environment
// as the rules of the client's machine keep it, and the session holds the shell of its client from the write that makes it. The same
// create sent again answers the session it made, and a create under the same request id that differs in its request or its client
// environment is refused. A create with neither makes a session as before.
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
	// A parent session must belong to the same profile, and the new session must be a fork or spawned from it
	if parent := request.GetParentId(); parent != "" {
		if _, err := s.own(ctx, store, profile, parent); err != nil {
			return nil, err
		}
		if relation := request.GetRelation(); relation != sessions.RelationFork && relation != sessions.RelationSpawned {
			return nil, connect.NewError(connect.CodeInvalidArgument, "A session made from another is a fork or spawned from it.")
		}
	}
	if request.GetRequestId() != "" || request.ClientEnv != nil {
		if request.GetParentId() != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"A session made from another session is made without a request id or a client environment, which only start a conversation.")
		}
		return s.reserve(ctx, store, profile, request)
	}
	// A window that runs its sessions without asking starts this session the same way, and the session keeps that setting
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: request.GetDirectory(), Profile: profile, Source: request.GetSource(),
		Title: request.GetTitle(), ParentId: request.GetParentId(), Relation: request.GetRelation(), Yolo: server.Yolo(ctx)})
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// reserve makes the session of a receipted create through the bindings of the store, in one write with its route, its receipt and the
// shell of its client, and answers the session the receipt names. The frozen policy holds the surface, no model, the folder, the create
// request as sorted JSON without its request id and client environment, and the client environment with the rules that kept it, both as
// sorted JSON or null when the create sent none. A created session then takes its title and the setting of a window that runs its sessions
// without asking.
func (s *service) reserve(ctx context.Context, store sessions.Store, profile string, request *sessionsv1.CreateRequest) (*sessionsv1.CreateResponse,
	error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, err
	}
	// The surface is named the way the store names the surface of a plain create, so one create request makes the same surface either way
	source := cmp.Or(strings.ToLower(strings.TrimSpace(request.GetSource())), createSource)
	params := map[string]any{"directory": request.GetDirectory(), "profile": profile, "source": source, "title": request.GetTitle()}
	asked, err := jsonx.Dumps(params, jsonx.Style{Sorted: true})
	if err != nil {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "request_json", "the create request has no JSON form"))
	}
	policy := map[string]any{"source": source, "model": nil, "cwd": request.GetDirectory(), "request_json": string(asked),
		"client_env_json": nil, "client_env_rules_json": nil}
	sent := map[string]any{}
	var settings map[string]any
	if env := request.GetClientEnv(); env != nil {
		values := env.GetValues()
		if values == nil {
			values = map[string]string{}
		}
		client, err := tools.FreezeClient(values, sessions.OnThisMachine(ctx, request.GetClientHost()),
			cfg.GetStringSlice(terminalconfig.ClientEnvPassthrough))
		if err != nil {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", err.Error()))
		}
		kept, err := sessions.NormaliseClientEnv(values, client)
		if err != nil {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", err.Error()))
		}
		frozen, err := jsonx.Dumps(kept, jsonx.Style{Sorted: true})
		if err != nil {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", "the client environment has no JSON form"))
		}
		rules, err := jsonx.Dumps(map[string]any{"behaviour": client.Behaviour, "names": client.Names, "prefixes": client.Prefixes,
			"secret": client.Secret}, jsonx.Style{Sorted: true})
		if err != nil {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", "the rules of the client environment have no JSON form"))
		}
		policy["client_env_json"], policy["client_env_rules_json"] = string(frozen), string(rules)
		sent["client_env"] = values
		settings = map[string]any{sessions.ClientKey: client}
	}
	principal := s.principal()
	requested := authority.RequestID(request.GetRequestId())
	id := authority.LocalID(profile, principal, requested)
	route := sessions.ChatKey(profile, "local", "dm", id)
	// The stamps read back with the six fraction digits Python's fromisoformat reads, the reader of a routing entry
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z07:00")
	origin := map[string]any{"platform": "local", "chat_id": id, "chat_type": "dm", "user_id": string(principal), "profile": profile}
	entry := map[string]any{"session_key": route, "session_id": id, "created_at": stamp, "updated_at": stamp, "platform": "local",
		"chat_type": "dm", "origin": origin}
	binding := authority.NewBinding{Profile: profile, Principal: principal, Request: requested, Session: id, Route: route, Entry: entry,
		Policy: policy, CreatedSource: source, Settings: settings}
	reserved, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Reserved, error) {
		return store.Bindings().Reserve(ctx, epoch, binding, sent, ownerRule())
	})
	if err != nil {
		return nil, failure(err)
	}
	if reserved.Created {
		if title := request.GetTitle(); title != "" {
			if _, err := store.SetTitle(ctx, id, title, sessions.TitleUser); err != nil {
				return nil, failure(err)
			}
		}
		if server.Yolo(ctx) {
			if err := store.Update(ctx, id, sessions.Change{Yolo: new(true)}); err != nil {
				return nil, failure(err)
			}
		}
	}
	session, err := store.Get(ctx, reserved.Binding.Session)
	if err != nil {
		return nil, failure(err)
	}
	// The same create sent again answers the session it made before, in which a turn may run now
	MarkRunning(ctx, store, profile, session)
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// List returns the sessions in the profile the filter asks for, or in the profile in use when the filter leaves the profile empty. An id in
// the filter that belongs to another profile matches nothing. Each session in whose conversation a turn of a live process runs now is
// marked as running one.
func (s *service) List(ctx context.Context, request *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	// The stamp is read before the rows, so a change between the two reads shows as a newer stamp and the client reads again
	response := &sessionsv1.ListResponse{}
	if revision, cookie, kept, err := store.ListRevision(ctx, sessions.ListWait); err == nil && kept {
		response.Revision, response.Cookie = revision, cookie
	} else if err == nil {
		if _, digest, err := store.ListDigest(ctx, sessions.ListWait); err == nil {
			response.Digest = digest
		}
	}
	list, more, err := store.List(ctx, filter)
	if err != nil {
		return nil, failure(err)
	}
	// A session whose conversation a turn of any live process holds now is marked as running one, as upstream's session tree marks it
	MarkRunning(ctx, store, filter.GetProfile(), list...)
	response.Sessions, response.More = list, more
	return response, nil
}

// MarkRunning marks each of the sessions in whose conversation a turn of a live process, this one or another, runs now, as upstream's
// session tree marks a running session (tui_gateway/project_tree_paging.py running_session_ids_for_home and _copy_session_row), and
// clears the mark of every other one. Every turn holds a turn lease while it runs, keyed on the conversation id of its session or on the
// session's own id when it has none, so every segment of a conversation that a compression continued is marked with it. The live leases
// of the profile are read once for all the sessions. A read that fails marks none, so an answer never fails on it
func MarkRunning(ctx context.Context, store sessions.Store, profile string, listed ...*sessionsv1.Session) {
	if len(listed) == 0 {
		return
	}
	running := map[string]bool{}
	for _, conversation := range store.Coordination().ActiveTurnLeases(ctx, profile) {
		running[conversation] = true
	}
	for _, session := range listed {
		if session != nil {
			session.TurnRunning = running[cmp.Or(session.GetConversationId(), session.GetId())]
		}
	}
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
	MarkRunning(ctx, store, session.GetProfile(), session)
	return &sessionsv1.GetResponse{Session: session, Messages: s.showMessages(s.config.In(session.GetProfile()), messages)}, nil
}

// Resolve returns the session the ref picks out, and with tip set the tip of its compression chain, the session a resume picks up.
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
	MarkRunning(ctx, store, session.GetProfile(), session)
	return &sessionsv1.ResolveResponse{Session: session}, nil
}

// Rename commits a receipted rename, which titles the live tip of the session's compression chain, and answers the title the tip holds.
func (s *service) Rename(ctx context.Context, request *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	return s.writer().Rename(ctx, store, session, request)
}

// Rename commits a receipted rename of the session, which titles the live tip of its compression chain, and answers the title the tip
// holds.
func (w Writer) Rename(ctx context.Context, store sessions.Store, session *sessionsv1.Session,
	request *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	out, err := w.mutate(ctx, store, session, request.GetRequestId(), request.ExpectedRevision, request.ExpectedGeneration,
		authority.Rename{Title: request.GetTitle()})
	if err != nil {
		return nil, err
	}
	title, _ := out.Result["title"].(string)
	return &sessionsv1.RenameResponse{Title: title}, nil
}

// Delete commits a receipted delete of the session and what a delete of it reaches, and answers every deleted id. With keep_pinned, a
// pinned session among them refuses the delete and nothing is removed. The mutation names no media root, so the store records the hosted
// documents of the inputs of the deleted sessions under the retained media root of their profile. Each deleted session is released from
// this process.
func (s *service) Delete(ctx context.Context, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	return s.writer().Delete(ctx, store, session, request)
}

// Delete commits a receipted delete of the session and what a delete of it reaches, and answers every deleted id, from the receipt for the
// same delete sent again. With keep_pinned, a pinned session among them refuses the delete and nothing is removed. The mutation names no
// media root, so the store records the hosted documents of the inputs of the deleted sessions under the retained media root of their
// profile. Each deleted session is released from this process.
func (w Writer) Delete(ctx context.Context, store sessions.Store, session *sessionsv1.Session,
	request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	command := authority.Delete{}
	if request.GetKeepPinned() {
		command.KeepPinned = new(true)
	}
	out, err := w.mutate(ctx, store, session, request.GetRequestId(), request.ExpectedRevision, request.ExpectedGeneration, command)
	if err != nil {
		return nil, err
	}
	// A replay carries no Gone, so the ids come from the result the receipt stored
	listed, _ := out.Result["deleted_ids"].([]any)
	ids := make([]string, 0, len(listed))
	for _, id := range listed {
		if text, ok := id.(string); ok {
			ids = append(ids, text)
		}
	}
	for _, id := range ids {
		w.Sessions.Release(ctx, id)
	}
	return &sessionsv1.DeleteResponse{Ids: ids}, nil
}

// Mark commits the marks, and the title when the request sets one, as one receipted sidebar change over the session's conversation and
// answers the session. Pinning brings a hidden session back into the lists unless the request sets hidden itself, save a hidden Bot
// Session, which stays hidden. A request that sets neither a mark nor a title answers the session unchanged.
func (s *service) Mark(ctx context.Context, request *sessionsv1.MarkRequest) (*sessionsv1.MarkResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, request.GetId()); err != nil {
		return nil, err
	}
	marked, err := s.writer().Mark(ctx, store, session, request, request.Title)
	if err != nil {
		return nil, err
	}
	// The marked session takes the place of its row in a list, so it carries the same mark of a running turn
	MarkRunning(ctx, store, session.GetProfile(), marked.GetSession())
	return marked, nil
}

// Mark commits the marks of the request, and the title when it is set, as one receipted sidebar change over the session's conversation,
// and answers the session. The title is written the way a rename writes it. Pinning brings a hidden session back into the lists unless the
// request sets hidden itself, save a hidden Bot Session, which stays hidden. A request that sets neither a mark nor a title answers the
// session unchanged, and one that marks the session read and unread at once is refused.
func (w Writer) Mark(ctx context.Context, store sessions.Store, session *sessionsv1.Session, request *sessionsv1.MarkRequest,
	title *string) (*sessionsv1.MarkResponse, error) {
	if request.GetRead() && request.GetUnread() {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "unread", "a request can't mark a session read and unread at once"))
	}
	command := authority.Sidebar{Title: title, Archived: request.Archived, Hidden: request.Hidden, Pinned: request.Pinned}
	switch {
	case request.GetRead():
		command.Unread = new(false)
	case request.GetUnread():
		command.Unread = new(true)
	}
	botChat := session.GetHidden() && session.GetTitle() == sessions.BotChat
	if request.GetPinned() && request.Hidden == nil && !botChat {
		command.Hidden = new(false)
	}
	if command.Title == nil && command.Archived == nil && command.Hidden == nil && command.Pinned == nil && command.Unread == nil {
		return &sessionsv1.MarkResponse{Session: session}, nil
	}
	if _, err := w.mutate(ctx, store, session, request.GetRequestId(), request.ExpectedRevision, request.ExpectedGeneration, command); err != nil {
		return nil, err
	}
	marked, err := store.Get(ctx, session.GetId())
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.MarkResponse{Session: marked}, nil
}

// Branch copies the session into a new one. A branch that carries a request id is a receipted branch of a local conversation, which copies
// the active messages before the message named and answers the copy the receipt names, also for the same branch sent again. Any other
// branch copies the session as before.
func (s *service) Branch(ctx context.Context, request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	branched, err := s.writer().Branch(ctx, store, session, request)
	if err != nil {
		return nil, err
	}
	// The same receipted branch sent again answers the copy it made before, in which a turn may run now
	MarkRunning(ctx, store, session.GetProfile(), branched.GetSession())
	return branched, nil
}

// Branch copies the session into a new one. A branch that carries a request id is a receipted branch of the conversation, which copies the
// active messages before the message named and answers the copy the receipt names, also for the same branch sent again. Any other branch
// copies the session as the store's plain branch does.
func (w Writer) Branch(ctx context.Context, store sessions.Store, session *sessionsv1.Session,
	request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	if request.GetRequestId() == "" {
		branched, err := store.Branch(ctx, request)
		if err != nil {
			return nil, failure(err)
		}
		return &sessionsv1.BranchResponse{Session: branched}, nil
	}
	command := authority.Branch{}
	if title := request.GetTitle(); title != "" {
		command.Title = &title
	}
	// The copy takes the active messages before the message named, so the last one it takes is the newest active message below it
	if before := request.GetBefore(); before > 0 {
		active, err := store.Messages(ctx, session.GetId(), sessions.Model)
		if err != nil {
			return nil, failure(err)
		}
		for _, m := range active {
			if id := m.GetId(); id < before && id > command.Through {
				command.Through = id
			}
		}
		if command.Through == 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The branch would copy no message, because no message of the session comes before it.")
		}
	}
	out, err := w.mutate(ctx, store, session, request.GetRequestId(), request.ExpectedRevision, request.ExpectedGeneration, command)
	if err != nil {
		return nil, err
	}
	child, _ := out.Result["branched_session_id"].(string)
	branched, err := store.Get(ctx, child)
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.BranchResponse{Session: branched}, nil
}
