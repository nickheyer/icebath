package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// insightDays is the default day window when InsightsRequest.Days is 0.
const insightDays = 30

type service struct {
	config   *config.Config
	sessions *sessions.Sessions
	prompts  *prompt.Prompt
	// tools provides tool definitions for trajectory headers.
	tools *tools.Registry
	// transports provides checkpoint pruners for imported sessions.
	transports *transport.Registry
	// terminal tells whether a profile's commands run on a remote machine, whose folders this machine cannot check.
	terminal *terminal.Terminal
	// worktrees makes the git worktree a new session starts in when its create request asks for one, and tells which worktree of its own a
	// session works in.
	worktrees *worktrees.Worktrees
	// host knows what each window declared about its client, which is the surface a session it creates is recorded under.
	host *server.Server
	// watching guards hubs so each store has at most one shared subscription.
	watching sync.Mutex
	hubs     map[sessions.Store]*hub
	// The answers of the creates, deletes, archives and imports that carried a request ID, which a request sent again with the same ID
	// gets instead of doing the work twice
	created  server.Receipts[*sessionsv1.CreateResponse]
	removed  server.Receipts[*sessionsv1.DeleteResponse]
	archived server.Receipts[*sessionsv1.ArchiveResponse]
	imported server.Receipts[*sessionsv1.ImportResponse]
	// The answers of the prunes, prompt refreshes and repairs, discards and notice reads that carried a request ID, which a request sent
	// again with the same ID gets instead of finding the sessions deleted, the turns discarded or the notices read
	pruned    server.Receipts[*sessionsv1.PruneResponse]
	refreshed server.Receipts[*sessionsv1.RefreshPromptsResponse]
	repaired  server.Receipts[*sessionsv1.RepairPromptsResponse]
	discarded server.Receipts[*sessionsv1.DiscardResponse]
	noticed   server.Receipts[*sessionsv1.NoticesResponse]
}

// Register adds SessionService to host and returns the verbs /storage and /search run on the same service. trees makes the worktree a new
// session asks for.
func Register(host *server.Server, cfg *config.Config, s *sessions.Sessions, prompts *prompt.Prompt, toolset *tools.Registry,
	transports *transport.Registry, terminals *terminal.Terminal, trees *worktrees.Worktrees) *Verbs {
	srv := &service{host: host, config: cfg, sessions: s, prompts: prompts, tools: toolset, transports: transports, terminal: terminals,
		worktrees: trees, hubs: map[sessions.Store]*hub{}}
	host.Register(srv)
	return verbsOf(srv)
}

func (s *service) Mount(services *connect.Server) {
	sessionsv1connect.RegisterSessionServiceHandler(services, s)
}

// Reads opens to an agent process the procedures that only read sessions and their transcripts, which its account's files show it
// already.
func (s *service) Reads() []string {
	return []string{sessionsv1connect.SessionServiceListProcedure, sessionsv1connect.SessionServiceGetProcedure,
		sessionsv1connect.SessionServiceResolveProcedure, sessionsv1connect.SessionServiceSearchProcedure,
		sessionsv1connect.SessionServicePromptsProcedure, sessionsv1connect.SessionServicePageProcedure,
		sessionsv1connect.SessionServiceExpandProcedure, sessionsv1connect.SessionServiceTimelineProcedure,
		sessionsv1connect.SessionServiceStoredProcedure, sessionsv1connect.SessionServiceStatsProcedure,
		sessionsv1connect.SessionServiceContinueProcedure}
}

func (s *service) store() (sessions.Store, error) {
	return s.sessions.Current()
}

// showMessage returns message with hidden tool call arguments redacted and every tool call labelled for client display.
func (s *service) showMessage(ctx context.Context, cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if s.tools == nil || message == nil {
		return message
	}
	return Labelled(lang.Of(ctx), s.tools, s.tools.Show(cfg, message))
}

// showMessages returns messages with hidden tool call arguments redacted and localized labels attached for client display.
func (s *service) showMessages(ctx context.Context, cfg *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if s.tools == nil || len(messages) == 0 {
		return messages
	}
	said := lang.Of(ctx)
	var index *labelIndex
	out := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		shown := s.tools.Show(cfg, m)
		if len(shown.GetToolCalls()) > 0 {
			if index == nil {
				index = newLabelIndex(s.tools)
			}
			shown = labelMessage(said, index, shown)
		}
		out[i] = shown
	}
	return out
}

// The sentences a request that ran out of time, or was stopped, gets when the session store had not answered it yet.
const (
	saidStoreLate    = "The session store did not answer before the request ran out of time. Try again."
	saidStoreStopped = "The request was stopped before the session store answered it."
)

// failure passes Connect errors through unchanged. A deadline keeps the code DeadlineExceeded and a cancellation the code Canceled,
// each with a sentence that says what happened, and any other error is FailedPrecondition with its text as a whole sentence. The
// error stays the cause in every case.
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, saidStoreLate).WithCause(err)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, saidStoreStopped).WithCause(err)
	}
	return server.Refuse(connect.CodeFailedPrecondition, sentenced{err})
}

// sentenced is an error whose text is the text of the error it holds, written as a whole sentence.
type sentenced struct{ error }

func (s sentenced) Error() string { return strs.Full(s.error.Error()) }

func (s sentenced) Unwrap() error { return s.error }

// storeSaid returns what failure tells a client about err, as a whole sentence without the code a Connect error's text starts with, for
// a message that names err among other things.
func storeSaid(err error) string {
	if refused, ok := errors.AsType[*connect.Error](failure(err)); ok {
		return strs.Full(refused.Message())
	}
	return strs.Full(err.Error())
}

// profileConfig resolves name to the active profile if empty and enforces ticket profile scope confinement.
func (s *service) profileConfig(ctx context.Context, name string) (*config.Config, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	if !server.Reaches(ctx, cfg.Profile()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "This ticket cannot access profile "+cfg.Profile()+".")
	}
	return cfg, nil
}

// profile resolves name to the active profile if empty, returning NotFound for unknown profiles.
func (s *service) profile(ctx context.Context, name string) (string, error) {
	cfg, err := s.profileConfig(ctx, name)
	if err != nil {
		return "", err
	}
	return cfg.Profile(), nil
}

// own fetches session id and verifies it belongs to the resolved profile, returning NotFound otherwise.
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

// resolved resolves ref (ID, unique ID prefix, or title) within the target profile.
func (s *service) resolved(ctx context.Context, store sessions.Store, name, ref string) (*sessionsv1.Session, error) {
	profile, err := s.profile(ctx, name)
	if err != nil {
		return nil, err
	}
	session, err := store.Resolve(ctx, profile, ref)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No session in %s matches %q. View sessions in /sessions.", profile, strings.TrimSpace(ref)))
	}
	return session, failure(err)
}

// scoped clones filter (or creates a new one) with Profile resolved to the target profile and a folder read into the workspace key the
// store matches.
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
	return placed(ctx, copied)
}

// guardConversation runs registered write guards across session id, its compression chain and tip, and its local conversation members.
func (s *service) guardConversation(ctx context.Context, store sessions.Store, id string) error {
	return Guard(ctx, s.sessions, store, id)
}

// Guard runs registered write guards across session id, its compression chain and tip, and its local conversation
// members, returning the first refusal. Used for non-destructive writes (renaming, marking, discarding lost turns)
// from both RPCs and slash commands, allowing sibling windows that the stricter delete guard would block.
func Guard(ctx context.Context, host *sessions.Sessions, store sessions.Store, id string) error {
	if !host.Guarded() {
		return nil
	}
	return guardWith(ctx, host, store, id, map[string]bool{})
}

// guardWith runs Guard on session id and its related sessions, tracking visited IDs in seen.
func guardWith(ctx context.Context, host *sessions.Sessions, store sessions.Store, id string, seen map[string]bool) error {
	check := func(target string) error {
		if target == "" || seen[target] {
			return nil
		}
		seen[target] = true
		return host.Guard(ctx, target)
	}
	if err := check(id); err != nil {
		return err
	}
	// Each lookup below widens the guard to related sessions affected by the write. Any lookup error fails
	// closed rather than proceeding unguarded against a session owned by another window. Missing sessions
	// are ignored via gone.
	tip, err := store.Tip(ctx, id)
	if err := gone(err); err != nil {
		return failure(err)
	}
	if err := check(tip); err != nil {
		return err
	}
	chain, err := store.Lineage(ctx, id)
	if err := gone(err); err != nil {
		return failure(err)
	}
	for _, member := range chain {
		if err := check(member); err != nil {
			return err
		}
	}
	if bindings := store.Bindings(); bindings != nil {
		members, err := bindings.ConversationIDs(ctx, id)
		if err := gone(err); err != nil {
			return failure(err)
		}
		for _, member := range members {
			if err := check(member); err != nil {
				return err
			}
		}
	}
	return nil
}

// gone returns err unless it says the session no longer exists, which a guard reads as nothing more to guard: a session deleted while
// the guard ran is no reason to refuse the write.
func gone(err error) error {
	if err == nil || errors.Is(err, sessions.ErrNotFound) {
		return nil
	}
	if refused, ok := errors.AsType[*fault.Refusal](err); ok && refused.Reason == fault.ReasonNotFound {
		return nil
	}
	return err
}

// guardDelete runs ending write guards across session id, its conversation, its delete footprint, and any subagent delegates.
func (s *service) guardDelete(ctx context.Context, store sessions.Store, id string) error {
	if !s.sessions.Guarded() {
		return nil
	}
	ctx = sessions.WithEnd(ctx)
	seen := map[string]bool{}
	if err := guardWith(ctx, s.sessions, store, id, seen); err != nil {
		return err
	}
	check := func(target string) error {
		if target == "" || seen[target] {
			return nil
		}
		seen[target] = true
		return s.sessions.Guard(ctx, target)
	}
	if runtime := store.Runtime(); runtime != nil {
		footprint, err := runtime.DeleteFootprint(ctx, id, ownerRule())
		if err := gone(err); err != nil {
			return failure(err)
		}
		for _, member := range footprint.Targets {
			if err := check(member); err != nil {
				return err
			}
		}
		for _, child := range footprint.Children {
			if err := check(child); err != nil {
				return err
			}
		}
	}
	delegates, err := store.Delegates(ctx, id)
	if err := gone(err); err != nil {
		return failure(err)
	}
	for _, delegate := range delegates {
		if err := check(delegate); err != nil {
			return err
		}
	}
	return nil
}

// tone maps a store line tone to its protobuf enum.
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

// Notices returns unread notices scoped to the requesting window and profile.
func (s *service) Notices(ctx context.Context, request *sessionsv1.NoticesRequest) (*sessionsv1.NoticesResponse, error) {
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	window := server.WindowID(ctx)
	return s.noticed.Once(ctx, profile+"\x00"+window, request.GetRequestId(), func() (*sessionsv1.NoticesResponse, error) {
		return &sessionsv1.NoticesResponse{Notices: s.sessions.Read(profile, window)}, nil
	})
}

// Insights aggregates session usage and activity for the requested profile, day window, and optional source.
func (s *service) Insights(ctx context.Context, request *sessionsv1.InsightsRequest) (*sessionsv1.InsightsResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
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

// Watch streams changed session IDs for the active profile; an empty ID list indicates any session may have changed.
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
	// The first message marks the stream open with no ID, once it joined the hub, so a client fetches the list once from here on and
	// misses no change made while the stream opened or while it was down.
	opened := &sessionsv1.WatchResponse{Opened: true}
	if revision, cookie, kept, err := store.ListRevision(ctx, sessions.ListWait); err == nil && kept {
		opened.ListRevision, opened.ListCookie = revision, cookie
	}
	if err := stream.Send(opened); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ids := <-changes:
			response := &sessionsv1.WatchResponse{Ids: ids}
			// Include list revision/cookie so clients can skip re-fetching if no listed columns changed.
			if revision, cookie, kept, err := store.ListRevision(ctx, sessions.ListWait); err == nil && kept {
				response.ListRevision, response.ListCookie = revision, cookie
			}
			if err := stream.Send(response); err != nil {
				return err
			}
		}
	}
}

// watchBuffer bounds queued watch notifications before collapsing into a full-refresh signal.
const watchBuffer = 64

// hub multiplexes a single store subscription across active Watch callers.
type hub struct {
	watchers map[*watcher]struct{}
	stop     func()
}

// watcher represents a single Watch stream subscribed to a profile.
type watcher struct {
	profile string
	changes chan []string
}

// join subscribes a profile watcher to store's shared hub and returns a channel and cleanup function.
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

// relay fans store change events out to matching profile watchers, collapsing backlogged queues to nil.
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
				// Drain queued updates and send nil to signal a full refresh for slow watchers.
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

// owner caches the resolved profile for a changed session ID; read is false if deleted or unreadable.
type owner struct {
	profile string
	read    bool
}

// owned fetches the profile for each session ID in ids.
func owned(ctx context.Context, store sessions.Store, ids []string) []owner {
	owners := make([]owner, len(ids))
	for i, id := range ids {
		if session, err := store.Get(ctx, id); err == nil {
			owners[i] = owner{profile: session.GetProfile(), read: true}
		}
	}
	return owners
}

// watched filters ids to those belonging to profile or unreadable (potentially deleted from profile).
// An empty ids slice broadcasts to all watchers as a wildcard refresh.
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
