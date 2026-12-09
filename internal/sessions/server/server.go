package server

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// insightDays is how many days insights cover when a request asks for zero days.
const insightDays = 30

type service struct {
	config   *config.Config
	sessions *sessions.Sessions
	prompts  *prompt.Prompt
	// tools defines the tools listed at the head of a session trajectory
	tools *tools.Registry
	// transports name the carriers that keep checkpoints of a provider's own compaction, which an import sheds from older live replies
	transports *transport.Registry
	// watching guards hubs: one shared store watch per store
	watching sync.Mutex
	hubs     map[sessions.Store]*hub
}

func Register(host *server.Server, cfg *config.Config, s *sessions.Sessions, prompts *prompt.Prompt, toolset *tools.Registry,
	transports *transport.Registry) {
	host.Register(&service{config: cfg, sessions: s, prompts: prompts, tools: toolset, transports: transports, hubs: map[sessions.Store]*hub{}})
}

func (s *service) Mount(services *connect.Server) {
	sessionsv1connect.RegisterSessionServiceHandler(services, s)
}

func (s *service) store() (sessions.Store, error) {
	return s.sessions.Current()
}

// showMessage returns message with hidden tool call arguments redacted for client display.
func (s *service) showMessage(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if s.tools == nil || message == nil {
		return message
	}
	return s.tools.Show(cfg, message)
}

// showMessages returns a slice of messages with each hidden tool call argument redacted for client display.
func (s *service) showMessages(cfg *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if s.tools == nil || len(messages) == 0 {
		return messages
	}
	out := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		out[i] = s.tools.Show(cfg, m)
	}
	return out
}

// failure turns a store error into the error a caller reads. A service error passes through unchanged, with its code and its details.
// Every fault error carries one, and so do the host errors that join the fault family: a *sessions.HeldError answers with the aborted
// code, and the caller may retry the task with force. Any other error becomes a failed precondition instead of an internal error. The
// failed precondition wraps the store error, so the server can word its messages in the request's language.
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

// profile returns the name of the profile a request asks for. An empty name means the profile in use: the window's profile, otherwise the
// profile the process started on. A profile that does not exist is not found.
func (s *service) profile(ctx context.Context, name string) (string, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return "", err
	}
	return cfg.Profile(), nil
}

// own returns the session with the id when it runs on the named profile, or on the profile in use when the name is empty. A session on
// another profile is not found, the same as an unknown id, so a request never learns that it exists.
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

// resolved returns the session that a ref picks out in the named profile, or in the profile in use when the name is empty. A ref is an id,
// the start of an id or a title. A ref to a session on another profile matches nothing, and a ref that matches nothing is not found.
func (s *service) resolved(ctx context.Context, store sessions.Store, name, ref string) (*sessionsv1.Session, error) {
	profile, err := s.profile(ctx, name)
	if err != nil {
		return nil, err
	}
	session, err := store.Resolve(ctx, profile, ref)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, "No session in "+profile+" matches “"+strings.TrimSpace(ref)+"”. Your sessions are in /sessions.")
	}
	return session, failure(err)
}

// scoped returns a copy of the filter set to the profile it asks for, or to the profile in use when it leaves the profile empty. A nil
// filter gives a new filter with only the profile set.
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

// tone converts a line tone from the store into the tone the stream sends.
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

// Notices returns the unread notices for the requesting window: those for every profile and those for the requested profile, or for the
// profile in use when the request leaves it empty, never those for another profile. Each window reads each notice once. A command has no
// window, so it reads them all.
func (s *service) Notices(ctx context.Context, request *sessionsv1.NoticesRequest) (*sessionsv1.NoticesResponse, error) {
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &sessionsv1.NoticesResponse{Notices: s.sessions.Read(profile, server.WindowID(ctx))}, nil
}

// Insights summarizes the sessions in the requested profile, or in the profile in use, over the requested number of days, and only those
// from the requested source when a source is given.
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

// Watch streams the ids of changed sessions in the profile in use. An empty list means any session may have changed.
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
			response := &sessionsv1.WatchResponse{Ids: ids}
			// A client whose last list carries the same revision and cookie skips the read of a change that no listed column saw
			if revision, cookie, kept, err := store.ListRevision(ctx, sessions.ListWait); err == nil && kept {
				response.ListRevision, response.ListCookie = revision, cookie
			}
			if err := stream.Send(response); err != nil {
				return err
			}
		}
	}
}

// watchBuffer is how many changes a watcher buffers, the same as a store watch, before they fold into one change for every session.
const watchBuffer = 64

// hub is one store watch that all its watchers share, so each change is read from the store only once.
type hub struct {
	watchers map[*watcher]struct{}
	stop     func()
}

// watcher is one Watch call: the profile it watches and the changes waiting to be sent.
type watcher struct {
	profile string
	changes chan []string
}

// join adds a watcher for the profile to the shared store watch, starting the watch for the first watcher. It returns the channel of
// changes for the watcher and a function that removes it, which stops the store watch when the last watcher leaves.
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

// relay sends each store change to every watcher it concerns until the last watcher leaves, reading each changed session once for all
// watchers. When a watcher falls behind, relay replaces the changes waiting for it with one change that means any session may have
// changed. A store watch that falls behind does the same.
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

// owner is the profile a changed session runs on, read once for all watchers, and whether reading it worked. A deleted session cannot be
// read.
type owner struct {
	profile string
	read    bool
}

// owned looks up the profile for each session in the change.
func owned(ctx context.Context, store sessions.Store, ids []string) []owner {
	owners := make([]owner, len(ids))
	for i, id := range ids {
		if session, err := store.Get(ctx, id); err == nil {
			owners[i] = owner{profile: session.GetProfile(), read: true}
		}
	}
	return owners
}

// watched returns the ids in a change that a watcher on the profile should see: sessions in its profile, and sessions that could not be
// read, which may have been in it. It reports false when every id belongs to another profile. A change with no ids means any session may
// have changed, so every watcher gets it unchanged.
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
