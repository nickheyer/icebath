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

// How often the follows are looked at for news, and how often those of tasks done or blocked a while are dropped on each board
const (
	check = 5 * time.Second
	sweep = time.Hour
)

// Tells the chats and sessions that follow tasks what became of them, those of the profiles whose schedules this icebath runs
type Notifier struct {
	// Settings every profile shares, which hold those of the board
	config *config.Config
	boards *board.Boards
	host   *runner.Runner
	chats  *gateway.Gateway
	// When the follows of each board were last swept, by slug, and whether the settings kept the follows from being told at the last look;
	// only the one look going at a time reads and writes them
	swept map[string]time.Time
	off   bool
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, chats *gateway.Gateway) *Notifier {
	return &Notifier{config: cfg, boards: boards, host: host, chats: chats, swept: map[string]time.Time{}}
}

// Sources of runs: none of its own, its wakes run as the board's
func (n *Notifier) Sources() []runner.Source { return nil }

// The notifier as a service of this icebath
func (n *Notifier) Service() runner.Service {
	return runner.Service{Name: "kanban.news", Title: "Kanban news", About: "Tells the chats and sessions that follow tasks what became of them",
		Claims: true}
}

// Looks for news every five seconds while the service runs
func (n *Notifier) Start(ctx context.Context, _ *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return check }, n.look)
}

// Tells the follows of every board what is new of their tasks while the settings have them told, saying so when the settings turn that
// off or on again
func (n *Notifier) look(ctx context.Context) error {
	if off := !n.config.GetBool(kanbanconfig.Notify); off != n.off {
		n.off = off
		if off {
			log.Info().Msg("The chats and sessions that follow tasks are not told what became of them while the settings turn that off")
		} else {
			log.Info().Msg("The chats and sessions that follow tasks are told what became of them again")
		}
	}
	if n.off {
		return nil
	}
	boards, err := n.boards.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("The boards could not be listed to tell the chats that follow their tasks")
		return nil
	}
	// Whether this icebath runs the schedules of each profile, asked once a look
	served := map[string]bool{}
	for _, b := range boards {
		if ctx.Err() != nil {
			break
		}
		n.board(ctx, b.Slug, served)
	}
	return nil
}

// Tells the follows on the board of the profiles whose schedules this icebath runs what is new of their tasks, those of a chat app only
// while the app is connected here; first, once an hour, the follows of tasks done or blocked longer than the settings keep them go
func (n *Notifier) board(ctx context.Context, slug string, served map[string]bool) {
	store, err := n.boards.Open(slug)
	if err != nil {
		log.Debug().Str("board", slug).Err(err).Msg("A board whose follows are told could not be opened")
		return
	}
	if time.Since(n.swept[slug]) >= sweep {
		n.swept[slug] = time.Now()
		retention := n.config.GetDuration(kanbanconfig.Retention)
		purged, err := store.Purge(ctx, retention)
		switch {
		case err != nil:
			log.Debug().Str("board", slug).Err(err).Msg("The follows of tasks done or blocked a while could not be dropped")
		case purged > 0:
			log.Info().Str("board", slug).Int("follows", purged).Dur("retention", retention).
				Msg("Dropped the follows of tasks done or blocked longer than the settings keep them")
		}
	}
	subs, err := store.Subscriptions(ctx, "", nil)
	if err != nil {
		log.Warn().Str("board", slug).Err(err).Msg("The follows of a board could not be read")
		return
	}
	// Newest event of each followed task a follow is told of, read once a look
	newest := map[string]int64{}
	for _, sub := range subs {
		if ctx.Err() != nil {
			return
		}
		here, asked := served[sub.Profile]
		if !asked {
			here = n.host.Scheduling(sub.Profile)
			served[sub.Profile] = here
		}
		if !here || !n.reached(sub) {
			continue
		}
		last, read := newest[sub.Task]
		if !read {
			last = n.latest(ctx, store, sub.Task)
			newest[sub.Task] = last
		}
		if last > sub.Seen {
			n.deliver(ctx, store, sub)
		}
	}
}

// Whether the place of the follow can be told something from this icebath: a session always, a chat while its app is connected here
func (n *Notifier) reached(sub board.Subscription) bool {
	if sub.Place == board.PlaceSession {
		return true
	}
	_, err := n.chats.Connection(sub.Profile, sub.Place)
	return err == nil
}

// Id of the newest event of the task of a kind a follow is told of, zero for none or when it can't be read
func (n *Notifier) latest(ctx context.Context, store *board.Store, task string) int64 {
	events, _, err := store.Events(ctx, board.EventQuery{Task: task, Kinds: kinds, Limit: 1})
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task).Err(err).Msg("The news of a followed task could not be read")
		return 0
	}
	if len(events) == 0 {
		return 0
	}
	return events[len(events)-1].ID
}
