package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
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

// principal returns the authority principal of the clients of this service. It names no server process, so the receipts a request left
// in the session store, and the session a create with a request ID reserved, are found again under the same principal by the server that
// takes the settings folder over after a restart, when a client sends the same request there.
func (s *service) principal() authority.Principal {
	return authority.PrincipalLocal.With("")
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
	// A window in yolo mode makes its sessions with approvals off, which lowers a protection, so it is held as /yolo is before the
	// session exists.
	if server.Yolo(ctx) {
		if why := tools.GuardOf(ctx); why != "" {
			return nil, connect.NewError(connect.CodePermissionDenied, why)
		}
		if err := server.Demand(ctx, server.CanLower, "/yolo"); err != nil {
			return nil, err
		}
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
	if request.GetParentId() != "" && request.GetWorktree() {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A child session works in its parent's folder, so it cannot start in a "+
			"worktree of its own.")
	}
	if request.GetRequestId() != "" || request.ClientEnv != nil {
		if request.GetParentId() != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"request_id and client_env are only valid for starting a new root session, not a child session.")
		}
		// The session store keeps the receipt that answers a create sent again after a restart. The receipt here makes a request sent
		// again while the first still runs wait for it and get its whole answer, and the first one finishes what it started after its
		// caller went away.
		return s.created.Once(ctx, alike(profile, request), request.GetRequestId(), func() (*sessionsv1.CreateResponse, error) {
			return s.reserve(lasting(ctx, request.GetRequestId()), store, profile, request)
		})
	}
	tree, err := s.startTree(ctx, profile, request)
	if err != nil {
		return nil, err
	}
	directory := request.GetDirectory()
	if tree != nil {
		directory = tree.Path
	}
	// Inherit the window's auto-approve (yolo) flag for sessions created in that window.
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: directory, Profile: profile, Source: s.madeOn(ctx, request),
		Title: request.GetTitle(), ParentId: request.GetParentId(), Relation: request.GetRelation(), ApprovalMode: windowMode(ctx)})
	if err != nil {
		s.abandonTree(tree)
		return nil, failure(err)
	}
	s.ownTree(profile, tree, session)
	s.markTrees(session)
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
	if request.Worktree != nil {
		params["worktree"] = request.GetWorktree()
	}
	if name := request.GetWorktreeName(); name != "" {
		params["worktree_name"] = name
	}
	asked, err := jsonx.Dumps(params, jsonx.Style{Sorted: true})
	if err != nil {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "request_json", "the create request cannot be serialized to JSON."))
	}
	// Only the first of the requests sharing a request_id makes the worktree: one sent again finds its session in the tree made first.
	cwd := request.GetDirectory()
	var tree *worktrees.Owned
	if _, err := store.Get(ctx, authority.LocalID(profile, s.principal(), authority.RequestID(request.GetRequestId()))); err != nil &&
		gone(err) == nil {
		if tree, err = s.startTree(ctx, profile, request); err != nil {
			return nil, err
		}
		if tree != nil {
			cwd = tree.Path
		}
	}
	// The tree made for this request is removed again on every way out that does not give it to the session the request creates,
	// including when a request with the same key made the session first.
	owned := false
	defer func() {
		if !owned {
			s.abandonTree(tree)
		}
	}()
	policy := map[string]any{"source": source, "model": nil, "cwd": cwd, "request_json": string(asked),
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
		s.ownTree(profile, tree, &sessionsv1.Session{Id: id, Profile: profile})
		owned = true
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
	s.markTrees(session)
	return &sessionsv1.CreateResponse{Session: session}, nil
}

// List returns sessions matching the filter in the requested profile (or the active profile if unspecified). IDs belonging to another
// profile are excluded, and each session with an active turn is flagged as running. A filter with tree returns the page as a tree with
// its tree fields filled, and says whether archived sessions were left out.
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
	s.markTrees(list...)
	if filter.GetPicker() {
		fillPicker(ctx, store, list)
	}
	if filter.GetTree() {
		list = s.treed(ctx, store, filter.GetProfile(), list)
		response.Archived = archivedLeft(ctx, store, filter)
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
	s.markTrees(session)
	return &sessionsv1.GetResponse{Session: session, Messages: s.displayed(ctx, s.config.In(session.GetProfile()), messages)}, nil
}

// Resolve returns the session matching ref, advancing to the tip of its compression chain when Tip is true, and lists the chain oldest
// first when Lineage is true.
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
	s.markTrees(session)
	response := &sessionsv1.ResolveResponse{Session: session}
	if request.GetLineage() {
		if response.Lineage, err = store.Lineage(ctx, session.GetId()); err != nil {
			return nil, failure(err)
		}
	}
	return response, nil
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
// root, and each deleted session is released from this process. With clear_blockers the lost turns and idle queues blocking the delete
// are cleared first, and a delete still blocked says which slash command clears the block. A delete sent again with the request ID of
// one that deleted the session gets the IDs that one deleted, from the receipt the session store kept, though the session is gone.
func (s *service) Delete(ctx context.Context, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.removed.Once(ctx, alike(profile, request), request.GetRequestId(), func() (*sessionsv1.DeleteResponse, error) {
		ctx := lasting(ctx, request.GetRequestId())
		if deleted, ok, err := s.deletedBefore(ctx, store, request); err != nil || ok {
			return deleted, err
		}
		session, err := s.own(ctx, store, profile, request.GetId())
		if err != nil {
			return nil, err
		}
		if err := s.guardDelete(ctx, store, session.GetId()); err != nil {
			return nil, err
		}
		if request.GetClearBlockers() {
			return s.unblocked(ctx, store, session, request)
		}
		deleted, err := s.writer().Delete(ctx, store, session, request)
		if err != nil {
			return nil, blocked(err)
		}
		return deleted, nil
	})
}

// deletedBefore returns the answer of the delete that request repeats: the IDs an earlier request with its request ID deleted, read from
// the receipt the session store kept with the deletion. It reports false for a request with no request ID, and for one whose ID deleted
// nothing yet.
func (s *service) deletedBefore(ctx context.Context, store sessions.Store, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse,
	bool, error) {
	runtime := store.Runtime()
	if request.GetRequestId() == "" || runtime == nil {
		return nil, false, nil
	}
	first, found, err := runtime.MutationReceipt(ctx, s.principal(), request.GetId(), request.GetRequestId())
	if err != nil {
		return nil, false, failure(err)
	}
	if !found || first["operation"] != authority.OperationDelete {
		return nil, false, nil
	}
	return &sessionsv1.DeleteResponse{Ids: deletedIDs(first)}, true, nil
}

// deletedIDs reads the IDs a deletion removed from the result of its receipt.
func deletedIDs(result map[string]any) []string {
	listed, _ := result["deleted_ids"].([]any)
	ids := make([]string, 0, len(listed))
	for _, id := range listed {
		if text, ok := id.(string); ok {
			ids = append(ids, text)
		}
	}
	return ids
}

// alike returns scope joined with a digest of the whole request, the scope of a receipt here. A request sent again with the same
// request ID and the same fields gets the first answer from it, while one that reuses a request ID with other fields reaches the
// session store, whose receipts refuse a request ID used for another change.
func alike(scope string, request proto.Message) string {
	// A request a handler was given decoded from the wire marshals again without fail.
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	sum := sha256.Sum256(data)
	return scope + "\x00" + hex.EncodeToString(sum[:])
}

// lasting returns ctx detached from its cancellation when the request carries a request ID, so a request whose caller went away
// finishes the work it began and leaves the answer a request sent again with the same ID gets. A request without one ends with its
// caller.
func lasting(ctx context.Context, request string) context.Context {
	if request == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// clearTries bounds the tries of a delete that clears its blockers: each try clears what blocks it in one session.
const clearTries = 8

// unblocked deletes session after clearing what blocks the delete in the sessions of its deletion tree. A lost turn is discarded, in
// the blocking session or else in session itself, and the queued messages of a blocking session that runs no turn are taken out by the
// registrants that run it. After each clearing the delete is tried again with the session's current revision and generation, so only
// the first try holds the fences of the request. A session still running a turn keeps the delete refused. What was opened only to take
// messages out is let go of at the end.
func (s *service) unblocked(ctx context.Context, store sessions.Store, session *sessionsv1.Session,
	request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	id := session.GetId()
	discarded, cleared := map[string]bool{}, map[string]bool{}
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for try := range clearTries {
		deleted, err := s.writer().Delete(ctx, store, session, request)
		if err == nil {
			return deleted, nil
		}
		refusal, ok := fault.Refused(err)
		if !ok {
			return nil, err
		}
		target := cmp.Or(refusal.Session, id)
		switch refusal.Reason {
		case fault.ReasonUnknownExecution:
			if discarded[target] {
				return nil, blocked(err)
			}
			discarded[target] = true
			if _, lost := DiscardTurns(ctx, store, target, nil); lost != nil {
				if target == id || discarded[id] {
					return nil, blocked(err)
				}
				discarded[id] = true
				if _, lost := DiscardTurns(ctx, store, id, nil); lost != nil {
					return nil, blocked(err)
				}
			}
		case fault.ReasonSessionBusy:
			if cleared[target] {
				return nil, blocked(err)
			}
			cleared[target] = true
			took, release, unqueued := s.sessions.Unblocked(ctx, target)
			releases = append(releases, release)
			if unqueued != nil || !took {
				return nil, blocked(err)
			}
		case fault.ReasonRevisionConflict, fault.ReasonStaleGeneration:
			// The fences of the request itself are the caller's to settle. A later try runs on a session read after a clearing.
			if try == 0 {
				return nil, err
			}
		default:
			return nil, err
		}
		if session, err = store.Get(ctx, id); err != nil {
			return nil, failure(err)
		}
		request = proto.Clone(request).(*sessionsv1.DeleteRequest)
		request.ExpectedRevision, request.ExpectedGeneration = nil, nil
	}
	return nil, blocked(fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "session "+id+" has work running", id))
}

// blocked returns err reworded to name the session that blocks a delete and the slash command, typed in that session, that clears the
// block when err is a session_busy or unknown_execution refusal, keeping its code and its refusal detail. Any other error is returned as
// it is.
func blocked(err error) error {
	refusal, ok := fault.Refused(err)
	if !ok {
		return err
	}
	blocking := "This session"
	if refusal.Session != "" {
		blocking = "Session " + refusal.Session
	}
	switch refusal.Reason {
	case fault.ReasonSessionBusy:
		return refusal.Said(blocking + " has queued messages or a running turn, so nothing was deleted. Run /queue clear in it to take " +
			"out its queued messages, or wait until its turn finishes, then delete it again.")
	case fault.ReasonUnknownExecution:
		return refusal.Said(blocking + " has a turn that stopped without a known outcome, so nothing was deleted. Run /discard in it to " +
			"mark its lost reply as handled, then delete it again.")
	}
	return err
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
	ids := deletedIDs(out.Result)
	for _, id := range ids {
		w.Sessions.Release(ctx, id)
	}
	return &sessionsv1.DeleteResponse{Ids: ids}, nil
}

// Mark applies session flags (and optional title) atomically across the session's conversation as a receipted mutation. Pinning unhides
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
	s.markTrees(marked.GetSession())
	return marked, nil
}

// Mark commits flag changes and any prompt or end reason in one receipted mutation.
func (w Writer) Mark(ctx context.Context, store sessions.Store, session *sessionsv1.Session, request *sessionsv1.MarkRequest,
	prompt *string, endReason string) (*sessionsv1.MarkResponse, error) {
	if request.GetRead() && request.GetUnread() {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "unread", "a session cannot be marked both read and unread."))
	}
	command := authority.Mark{Title: request.Title, Archived: request.Archived, Hidden: request.Hidden, Pinned: request.Pinned,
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
// messages strictly before `before`, replaying the branched session on retries. Without request_id, it performs an unreceipted branch
// recorded under the source the request names, else the client kind the caller's window declared, as Create records it.
func (s *service) Branch(ctx context.Context, request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.BranchRequest)
	request.Source = s.host.Caller(ctx, request.GetSource()).Stamp()
	branched, err := s.writer().Branch(ctx, store, session, request)
	if err != nil {
		return nil, err
	}
	// Replayed branches return the previously created copy, which may already be executing a turn.
	MarkRunning(ctx, store, session.GetProfile(), branched.GetSession())
	s.markTrees(branched.GetSession())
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

// placeable checks the directory of a new session. A local backend needs an absolute path on this machine, and a profile whose commands
// run on a remote machine takes the folder as the remote shell resolves it (an absolute POSIX path, ~ or ~/...), which this machine
// never checks or expands.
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
