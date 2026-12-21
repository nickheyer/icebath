package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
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
	// epochInstance identifies session changes committed under this process's epoch.
	epochInstance = "sessions"
	// epochTries is the number of retry attempts under a new epoch if another process start retires the current epoch.
	epochTries = 3
)

// fenced runs verb under this process's active epoch, starting an epoch if needed and retrying under a new epoch if another process start retires it.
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

// principal returns the authority principal for local clients of this service.
func (s *service) principal() authority.Principal {
	return authority.PrincipalLocal.With(s.sessions.Key())
}

// writer returns a receipted session Writer for this service's local client principal.
func (s *service) writer() Writer {
	return Writer{Principal: s.principal(), Sessions: &s.sessions.Registry}
}

// Writer commits receipted session mutations for a single sender across the session service and HTTP API. Principal scopes receipts so
// duplicate mutations replay from receipt, and Sessions releases external resources owned by deleted sessions. Callers must verify
// session profile membership and write permissions beforehand.
type Writer struct {
	Principal authority.Principal
	Sessions  *sessions.Registry
}

// ownerRule returns the owner matching rule for stored mutation stamps, defaulting to strict mode when the OS account cannot be read.
func ownerRule() *authority.OwnerRule {
	subject, err := authority.HostOwner()
	if err != nil {
		return nil
	}
	return &authority.OwnerRule{HostSubject: subject}
}

// mutate commits a receipted session mutation via the store's runtime authority. It generates a fresh request ID if none is supplied
// so unkeyed calls execute once without replay, and fills revision and generation from current session state when omitted.
//
// When retrying a keyed request that omits revision or generation, the fence recorded in the first attempt's
// receipt is reused. Because the committed change has already advanced the session and the receipt digest
// covers the fence, recomputing from the current session would look like a conflicting mutation under the same request ID.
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
	if request != "" && (revision == nil || generation == nil && turn != nil) {
		first, ok, err := store.Runtime().MutationReceipt(ctx, w.Principal, session.GetId(), request)
		if err != nil {
			return authority.Mutated{}, failure(err)
		}
		if ok && first["operation"] == command.Operation() {
			if was, recorded := wholeNumber(first["expected_revision"]); recorded && revision == nil {
				expected = authority.Revision(was)
			}
			if was, recorded := wholeNumber(first["expected_generation"]); recorded && generation == nil && turn != nil {
				turn = new(authority.Generation(was))
			}
		}
	}
	mutation := authority.Mutation{MutationRequest: authority.MutationRequest{Principal: w.Principal, Session: session.GetId(),
		Request: authority.RequestID(request), Revision: expected, Generation: turn, Command: command}, Owner: ownerRule()}
	out, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Mutated, error) {
		return store.Runtime().Mutate(ctx, epoch, mutation)
	})
	return out, failure(err)
}

// wholeNumber extracts an exact integer from a stored JSON receipt value v (decoded as float64),
// returning false if v is not an integer.
func wholeNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), n == float64(int64(n))
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		whole, err := n.Int64()
		return whole, err == nil
	}
	return 0, false
}

// windowMode returns the initial approval mode for a session created by the calling window:
// off when the window skips approvals, or empty to inherit the profile mode.
func windowMode(ctx context.Context) string {
	if server.Yolo(ctx) {
		return approvalsconfig.Off
	}
	return ""
}

// Create creates a session in the requested profile. When request_id or client_env is provided, it reserves a local conversation with
// a receipt, derives the session ID from request_id, freezes the create request and filtered client environment in policy, and stores the
// client's working directory. Duplicate requests with the same request_id return the original session, whereas mismatched parameters fail.
func (s *service) Create(ctx context.Context, request *sessionsv1.CreateRequest) (*sessionsv1.CreateResponse, error) {
	if err := s.placeable(ctx, request); err != nil {
		return nil, err
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// A parent session must belong to the same profile and use a fork or spawned relation.
	if parent := request.GetParentId(); parent != "" {
		if _, err := s.own(ctx, store, profile, parent); err != nil {
			return nil, err
		}
		if relation := request.GetRelation(); relation != sessions.RelationFork && relation != sessions.RelationSpawned {
			return nil, connect.NewError(connect.CodeInvalidArgument, "A child session must have relation fork or spawned.")
		}
	}
	if request.GetRequestId() != "" || request.ClientEnv != nil {
		if request.GetParentId() != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"request_id and client_env are only valid for starting a new root session, not a child session.")
		}
		return s.reserve(ctx, store, profile, request)
	}
	// Inherit the window's auto-approve (yolo) flag for sessions created in that window.
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: request.GetDirectory(), Profile: profile, Source: s.madeOn(ctx, request),
		Title: request.GetTitle(), ParentId: request.GetParentId(), Relation: request.GetRelation(), ApprovalMode: windowMode(ctx)})
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// madeOn returns the source a session the request creates is recorded under: the one the request names, else the client kind the
// caller's window declared, else surface.Unstated. Nothing here assumes which client is calling.
func (s *service) madeOn(ctx context.Context, request *sessionsv1.CreateRequest) string {
	return s.host.Caller(ctx, request.GetSource()).Stamp()
}

// reserve atomically creates a receipted session along with its route, receipt, and client working directory, returning the session from
// the receipt. The frozen policy records the source, unset model, directory, sorted request parameters (excluding request_id and
// client_env), and filtered client environment plus rules. The resulting session applies the requested title and window yolo setting.
func (s *service) reserve(ctx context.Context, store sessions.Store, profile string, request *sessionsv1.CreateRequest) (*sessionsv1.CreateResponse,
	error) {
	cfg, err := s.profileConfig(ctx, profile)
	if err != nil {
		return nil, err
	}
	// Normalize source identically to store.Create so receipted and plain creates produce the same value.
	source := s.madeOn(ctx, request)
	params := map[string]any{"directory": request.GetDirectory(), "profile": profile, "source": source, "title": request.GetTitle()}
	asked, err := jsonx.Dumps(params, jsonx.Style{Sorted: true})
	if err != nil {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "request_json", "the create request cannot be serialized to JSON."))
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
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", "the client environment cannot be serialized to JSON."))
		}
		rules, err := jsonx.Dumps(map[string]any{"behaviour": client.Behaviour, "names": client.Names, "prefixes": client.Prefixes,
			"secret": client.Secret}, jsonx.Style{Sorted: true})
		if err != nil {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "client_env", "the client environment rules cannot be serialized to JSON."))
		}
		policy["client_env_json"], policy["client_env_rules_json"] = string(frozen), string(rules)
		sent["client_env"] = values
		settings = map[string]any{sessions.ClientKey: client}
	}
	principal := s.principal()
	requested := authority.RequestID(request.GetRequestId())
	id := authority.LocalID(profile, principal, requested)
	route := sessions.ChatKey(profile, "local", "dm", id)
	// Format timestamps with six fractional digits to match Python fromisoformat used by routing readers.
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
		if mode := windowMode(ctx); mode != "" {
			if err := store.Update(ctx, id, sessions.Change{ApprovalMode: &mode}); err != nil {
				return nil, failure(err)
			}
		}
	}
	session, err := store.Get(ctx, reserved.Binding.Session)
	if err != nil {
		return nil, failure(err)
	}
	// Replayed creates return the existing session, which may currently be executing a turn.
	MarkRunning(ctx, store, profile, session)
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// List returns sessions matching the filter in the requested profile (or the active profile if unspecified). IDs belonging to another
// profile are excluded, and each session with an active turn is flagged as running.
func (s *service) List(ctx context.Context, request *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	if err := paged(filter); err != nil {
		return nil, err
	}
	// Read the revision/digest before rows so concurrent changes advance the stamp for subsequent reads.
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
	// Flag sessions belonging to conversations with an active turn in any live process.
	MarkRunning(ctx, store, filter.GetProfile(), list...)
	if filter.GetPicker() {
		fillPicker(ctx, store, list)
	}
	response.Sessions, response.More, response.NextCursor = list, more, nextCursor(filter, more)
	return response, nil
}

// MarkRunning sets TurnRunning on each session belonging to a conversation that currently has an active turn lease in any live process
// (matching upstream project_tree_paging.py behavior) and clears it on all others. Leases are keyed by conversation ID (or session ID when
// unset), so every compacted segment in the conversation reflects the active state. Lease read errors are ignored so listings never fail.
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
	return &sessionsv1.GetResponse{Session: session, Messages: s.displayed(ctx, s.config.In(session.GetProfile()), messages)}, nil
}

// Resolve returns the session matching ref, advancing to the tip of its compression chain when Tip is true.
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

// Rename commits a receipted rename on the active tip of the session's compression chain and returns the resulting title.
func (s *service) Rename(ctx context.Context, request *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.guardConversation(ctx, store, session.GetId()); err != nil {
		return nil, err
	}
	return s.writer().Rename(ctx, store, session, request)
}

// Rename commits a receipted rename on the active tip of the session's compression chain and returns the resulting title.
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

// Delete commits a receipted deletion of the session and its descendants, returning all deleted IDs. When keep_pinned is true, any pinned
// session in the tree aborts the deletion. Hosted documents referenced by deleted sessions remain tracked under the profile's retained media
// root, and each deleted session is released from this process.
func (s *service) Delete(ctx context.Context, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.guardDelete(ctx, store, session.GetId()); err != nil {
		return nil, err
	}
	return s.writer().Delete(ctx, store, session, request)
}

// Delete commits a receipted deletion of the session and its descendants, replaying deleted IDs from the receipt on duplicate requests.
// When keep_pinned is true, any pinned session in the tree aborts the deletion. Hosted documents referenced by deleted sessions remain tracked
// under the profile's retained media root, and each deleted session is released from this process.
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
	// Replayed deletions have empty Gone slices, so read deleted IDs from the receipt result.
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

// Mark applies sidebar flags (and optional title) atomically across the session's conversation as a receipted mutation. Pinning unhides
// hidden sessions unless hidden is explicitly set, except hidden BotChat sessions which stay hidden. Requests with no fields to update return
// the session unchanged.
func (s *service) Mark(ctx context.Context, request *sessionsv1.MarkRequest) (*sessionsv1.MarkResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.guardConversation(ctx, store, session.GetId()); err != nil {
		return nil, err
	}
	marked, err := s.writer().Mark(ctx, store, session, request, nil, "")
	if err != nil {
		return nil, err
	}
	// Refresh TurnRunning so the returned session matches list entries.
	MarkRunning(ctx, store, session.GetProfile(), marked.GetSession())
	return marked, nil
}

// Mark commits sidebar changes and any prompt or end reason in one receipted mutation.
func (w Writer) Mark(ctx context.Context, store sessions.Store, session *sessionsv1.Session, request *sessionsv1.MarkRequest,
	prompt *string, endReason string) (*sessionsv1.MarkResponse, error) {
	if request.GetRead() && request.GetUnread() {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "unread", "a session cannot be marked both read and unread."))
	}
	command := authority.Sidebar{Title: request.Title, Archived: request.Archived, Hidden: request.Hidden, Pinned: request.Pinned,
		SystemPrompt: prompt, EndReason: endReason}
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
	if len(command.Payload()) == 0 {
		if rev := request.ExpectedRevision; rev != nil && *rev != session.GetRuntimeRevision() {
			return nil, failure(fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "The session changed since it was read."))
		}
		if gen := request.ExpectedGeneration; gen != nil && *gen != session.GetRuntimeGeneration() {
			return nil, failure(fault.Refuse(fault.ReasonStaleGeneration, "expected_generation", "The session generation changed since it was read."))
		}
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

// Branch copies the session into a new branch session. When request_id is supplied, it records a receipted branch copying active
// messages strictly before `before`, replaying the branched session on retries. Without request_id, it performs an unreceipted branch.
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
	// Replayed branches return the previously created copy, which may already be executing a turn.
	MarkRunning(ctx, store, session.GetProfile(), branched.GetSession())
	return branched, nil
}

// Branch copies the session into a new branch session. When request_id is supplied, it records a receipted branch copying active
// messages strictly before `before`, replaying the branched session on retries. Without request_id, it delegates to store.Branch.
func (w Writer) Branch(ctx context.Context, store sessions.Store, session *sessionsv1.Session,
	request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	// A branch copies what was said, so a session nobody has written in yet, or a cut before its first message, has nothing to copy.
	said, err := store.Conversation(ctx, session.GetId(), sessions.Display, true)
	if err != nil {
		return nil, failure(err)
	}
	if !slices.ContainsFunc(said, func(m *sessionsv1.Message) bool {
		spoken := m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT
		return spoken && strings.TrimSpace(m.GetText()) != "" && (request.GetBefore() <= 0 || m.GetId() < request.GetBefore())
	}) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "There is nothing to branch yet. Send a message first.")
	}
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
	// Select the newest active message strictly before the requested cutoff ID.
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
			return nil, connect.NewError(connect.CodeInvalidArgument, "No session messages precede the requested branch cutoff.")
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

// placeable checks the directory of a new session. A local backend needs an absolute path on this machine; a profile whose terminal runs
// on a remote machine takes the folder as the remote shell resolves it (an absolute POSIX path, ~ or ~/...), which this machine never
// checks or expands.
func (s *service) placeable(ctx context.Context, request *sessionsv1.CreateRequest) error {
	directory := request.GetDirectory()
	if filepath.IsAbs(directory) {
		return nil
	}
	if s.terminal != nil {
		cfg, err := s.profileConfig(ctx, request.GetProfile())
		if err != nil {
			return err
		}
		if backend, err := s.terminal.Configured(cfg); err == nil && backend.Remote {
			if directory == "~" || strings.HasPrefix(directory, "~/") || strings.HasPrefix(directory, "/") {
				return nil
			}
			return connect.NewError(connect.CodeInvalidArgument, "A folder on the remote machine is written as an absolute path or starts "+
				"with ~, such as ~/code/site.")
		}
	}
	return connect.NewError(connect.CodeInvalidArgument, "A new session's directory must be an absolute path, such as /home/you/project.")
}
