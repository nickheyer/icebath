package server

import (
	"context"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// watchSettle is how close in time changes must land to go out in one message.
const watchSettle = 100 * time.Millisecond

// moves broadcasts that a Verbs call changed the roster or a bot session: a bot added, removed or retitled, a bot session made or
// archived, or a loop guard pause lifted. The zero value is ready to use.
type moves struct {
	mu sync.Mutex
	ch chan struct{}
}

// next returns a channel that closes at the next change.
func (m *moves) next() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch == nil {
		m.ch = make(chan struct{})
	}
	return m.ch
}

// tell closes the channel next returned, waking everyone waiting on it.
func (m *moves) tell() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch != nil {
		close(m.ch)
		m.ch = nil
	}
}

// nudge wakes a watch through its one-slot wake channel without blocking.
func nudge(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// watching keeps the wake sources for one Watch stream besides the shared signals: a run follower per local bot profile, and a waiter per
// busy bot session that wakes the stream when the session goes idle.
type watching struct {
	ctx  context.Context
	wake chan struct{}
	// Run follower cancels by local bot profile.
	runs map[string]context.CancelFunc
	// Bot sessions with a waiter for their reply to end.
	mu    sync.Mutex
	quiet map[string]bool
}

// follow keeps one run follower for each profile in local, and ends any follower for a profile that left local.
func (w *watching) follow(s *service, local map[string]bool) {
	for name, cancel := range w.runs {
		if !local[name] {
			cancel()
			delete(w.runs, name)
		}
	}
	for name := range local {
		if _, ok := w.runs[name]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(w.ctx)
		w.runs[name] = cancel
		go func() {
			// A follower ends with its context, and an error it meets only means this profile stops waking the stream.
			_ = s.verbs.host.FollowRuns(ctx, name, func() error {
				nudge(w.wake)
				return nil
			})
		}()
	}
}

// await starts a waiter that wakes the stream when the busy session goes idle, unless one already waits for it.
func (w *watching) await(s *service, session string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.quiet[session] {
		return
	}
	idle := s.verbs.host.Quiet(session)
	if idle == nil {
		return
	}
	w.quiet[session] = true
	go func() {
		select {
		case <-w.ctx.Done():
		case <-idle:
			nudge(w.wake)
		}
		w.mu.Lock()
		delete(w.quiet, session)
		w.mu.Unlock()
	}()
}

// stop ends every run follower.
func (w *watching) stop() {
	for _, cancel := range w.runs {
		cancel()
	}
}

// Watch streams the bot roster and, with bot set, one bot with its newest messages. The first message carries both and sets
// snapshot_end, and each later message carries the changes. It wakes on writes to the bot message store (by this or another icebath
// process), on runs in local bot profiles from any icebath process, on a busy bot session going idle, on profile changes, on roster
// changes through these verbs, and, while the roster lists peer bots, when the peer roster cache ends.
func (s *service) Watch(ctx context.Context, request *botsv1.WatchRequest, stream botsv1connect.BotsServiceWatchServerStream) error {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	said := lang.Of(ctx)
	words, count := strings.TrimSpace(request.GetBot()), int(request.GetMessages())
	if words != "" {
		if _, err := s.verbs.named(ctx, from, words); err != nil {
			return failure(err)
		}
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	w := &watching{ctx: ctx, wake: make(chan struct{}, 1), runs: map[string]context.CancelFunc{}, quiet: map[string]bool{}}
	defer w.stop()
	stop := s.verbs.config.FollowProfiles(func() { nudge(w.wake) })
	defer stop()
	var shownRoster *botsv1.RosterResponse
	var shownBot *botsv1.BotResponse
	for first := true; ; first = false {
		// Read the signals first, so a change during the read wakes the next pass.
		stirred, shifted, moved := s.store.Stirred(), s.verbs.host.Shifted(), s.verbs.moved.next()
		listed, unreached, others, err := s.verbs.Roster(ctx, from)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return failure(err)
		}
		out := &botsv1.WatchResponse{SnapshotEnd: first}
		if now := toRoster(said, listed, unreached, others); !proto.Equal(now, shownRoster) {
			out.Roster, shownRoster = now, now
		}
		if words != "" {
			now, err := s.bot(ctx, from, said, words, count)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if !proto.Equal(now, shownBot) {
				out.Bot, shownBot = now, now
			}
		}
		if first || out.Roster != nil || out.Bot != nil {
			if err := stream.Send(out); err != nil {
				return err
			}
		}
		local, peered := map[string]bool{}, len(unreached) > 0
		for _, entry := range listed {
			switch {
			case entry.Bot.Peer != "":
				peered = true
			case entry.Bot.Link == "":
				local[entry.Bot.Profile] = true
				if entry.Busy && entry.Chat != nil {
					w.await(s, entry.Chat.GetId())
				}
			}
		}
		w.follow(s, local)
		if !w.settle(stirred, shifted, moved, peered) {
			return nil
		}
	}
}

// settle waits for the next change signal, or for the peer roster cache to end when peered is set, and then for watchSettle. It
// reports false once the stream ends.
func (w *watching) settle(stirred, shifted, moved <-chan struct{}, peered bool) bool {
	var due <-chan time.Time
	if peered {
		peers := time.NewTimer(roster.PeerFresh)
		defer peers.Stop()
		due = peers.C
	}
	select {
	case <-w.ctx.Done():
		return false
	case <-stirred:
	case <-shifted:
	case <-moved:
	case <-w.wake:
	case <-due:
	}
	gather := time.NewTimer(watchSettle)
	defer gather.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-gather.C:
		return true
	}
}
