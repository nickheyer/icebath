package notify

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Retry delay when a chat platform is offline, and interval between stale subscription sweeps.
const (
	check = 5 * time.Second
	sweep = time.Hour
)

// Notifier delivers task updates to subscribed chats and sessions for profiles scheduled by this instance.
type Notifier struct {
	// Shared settings across all profiles, including kanban config.
	config *config.Config
	boards *board.Boards
	host   *runner.Runner
	chats  *gateway.Gateway
	// Last retention sweep time per board and previous enabled state; accessed only from the single poll loop.
	swept map[string]time.Time
	off   bool
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, chats *gateway.Gateway) *Notifier {
	return &Notifier{config: cfg, boards: boards, host: host, chats: chats, swept: map[string]time.Time{}}
}

// Sources returns nil because wake turns run under the board source.
func (n *Notifier) Sources() []runner.Source { return nil }

// Service describes the kanban notification service for the runner host.
func (n *Notifier) Service() runner.Service {
	return runner.Service{Name: "kanban.news", Title: "Kanban news", About: "Sends task updates to subscribed chats and sessions",
		Claims: true}
}

// Start watches board database files and delivers pending updates while boards exist.
func (n *Notifier) Start(ctx context.Context, _ *runner.Runner) error {
	// Watch database files updated by other icebath instances without opening them prematurely.
	n.host.WatchDatabases(n.boards.DataFiles)
	settings := make(chan struct{}, 1)
	stop := n.config.Follow(func() {
		select {
		case settings <- struct{}{}:
		default:
		}
	})
	defer stop()
	for ctx.Err() == nil {
		if !n.boards.Any() && !n.boards.Await(ctx) {
			return nil
		}
		// Subscribe to change signals before polling so concurrent writes trigger the next pass.
		stirred, shifted := n.boards.Stirred(), n.host.Shifted()
		wait := sweep
		if n.look(ctx) {
			wait = check
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-stirred:
		case <-shifted:
		case <-settings:
		case <-timer.C:
		}
		timer.Stop()
	}
	return nil
}

// look polls all initialized boards for pending subscription updates and reports whether any wait on a disconnected chat platform.
func (n *Notifier) look(ctx context.Context) bool {
	if off := !n.config.GetBool(kanbanconfig.Notify); off != n.off {
		n.off = off
		if off {
			log.Info().Msg("Task notifications for subscribed chats and sessions are disabled in settings")
		} else {
			log.Info().Msg("Task notifications for subscribed chats and sessions are enabled")
		}
	}
	if n.off {
		return false
	}
	boards, err := n.boards.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list boards for task notifications")
		return false
	}
	// Cache runner scheduling ownership per profile for this pass.
	served := map[string]bool{}
	waiting := false
	for _, b := range boards {
		if ctx.Err() != nil {
			break
		}
		// Skip uninitialized boards so notification polling does not create the default board.
		if !n.boards.Made(b.Slug) {
			continue
		}
		waiting = n.board(ctx, b.Slug, served) || waiting
	}
	return waiting
}

// board purges expired subscriptions hourly and delivers pending task updates for profiles scheduled here.
func (n *Notifier) board(ctx context.Context, slug string, served map[string]bool) bool {
	store, err := n.boards.Open(slug)
	if err != nil {
		log.Debug().Str("board", slug).Err(err).Msg("Failed to open board for pending notifications")
		return false
	}
	if time.Since(n.swept[slug]) >= sweep {
		n.swept[slug] = time.Now()
		retention := n.config.GetDuration(kanbanconfig.Retention)
		purged, err := store.Purge(ctx, retention)
		switch {
		case err != nil:
			log.Debug().Str("board", slug).Err(err).Msg("Failed to purge expired subscriptions")
		case purged > 0:
			log.Info().Str("board", slug).Int("subscriptions", purged).Dur("retention", retention).
				Msg("Purged expired subscriptions past configured retention")
		}
	}
	subs, err := store.Subscriptions(ctx, "", nil)
	if err != nil {
		log.Warn().Str("board", slug).Err(err).Msg("Failed to read board subscriptions")
		return false
	}
	// Cache the latest relevant event ID per task during this pass.
	newest := map[string]int64{}
	waiting := false
	for _, sub := range subs {
		if ctx.Err() != nil {
			return waiting
		}
		here, asked := served[sub.Profile]
		if !asked {
			here = n.host.Scheduling(sub.Profile)
			served[sub.Profile] = here
		}
		if !here {
			continue
		}
		last, read := newest[sub.Task]
		if !read {
			last = n.latest(ctx, store, sub.Task)
			newest[sub.Task] = last
		}
		switch {
		case last <= sub.Seen:
		case n.reached(sub):
			n.deliver(ctx, store, sub)
		default:
			waiting = true
		}
	}
	return waiting
}

// reached reports whether the subscription target is reachable from this instance.
func (n *Notifier) reached(sub board.Subscription) bool {
	if sub.Place == board.PlaceSession {
		return true
	}
	_, err := n.chats.Connection(sub.Profile, sub.Place)
	return err == nil
}

// latest returns the highest event ID for task matching kinds, or 0 if none exist or on error.
func (n *Notifier) latest(ctx context.Context, store *board.Store, task string) int64 {
	events, _, err := store.Events(ctx, board.EventQuery{Task: task, Kinds: kinds, Limit: 1})
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task).Err(err).Msg("Failed to read latest event for subscribed task")
		return 0
	}
	if len(events) == 0 {
		return 0
	}
	return events[len(events)-1].ID
}
