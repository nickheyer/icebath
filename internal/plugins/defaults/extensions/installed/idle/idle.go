// Package idle runs the background jobs extensions register for while a scheduled profile is idle.
package idle

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// tick is how often scheduled profiles are checked for due idle tasks.
const tick = 5 * time.Minute

// tasks is the runner service that polls idle tasks in the profiles this process schedules.
type tasks struct {
	host     *extensions.Extensions
	config   *config.Config
	sessions *sessions.Registry
}

func Register(registry *runner.Registry, kinds *extensions.Registry, stores *sessions.Registry, cfg *config.Config) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "idle task", Spec: &protocolv1.IdleTask{}}}})
	registry.Register(&tasks{host: kinds.Host(), config: cfg, sessions: stores})
}

// Sources returns nil because idle tasks start no agent runs.
func (*tasks) Sources() []runner.Source { return nil }

func (*tasks) Service() runner.Service {
	return runner.Service{Name: "extension-idle", Title: "Extension idle tasks", About: "Runs extension background jobs while a profile is idle",
		Claims: true}
}

// Start polls the profiles this process schedules and starts each idle task that is due. Runs started here stop with the service, and a
// run still going then records nothing, so it runs again later.
func (t *tasks) Start(ctx context.Context, host *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return tick }, func(ctx context.Context) error {
		names, err := profile.Names(t.config)
		if err != nil {
			log.Debug().Err(err).Msg("Extension idle tasks could not list profiles")
			return nil
		}
		for _, name := range names {
			if !host.Starts(name) {
				continue
			}
			cfg, err := t.config.Of(name)
			if err != nil || extensions.Safe(cfg) {
				continue
			}
			last, ok := t.lastActive(ctx, cfg, host)
			if !ok {
				continue
			}
			t.host.RunIdleTasks(ctx, cfg, time.Since(last))
		}
		return nil
	})
}

// lastActive returns when a session of cfg's profile last changed, leaving out scheduled and other runner-started sessions, which are not
// the user's activity. The zero time means no session ever ran.
func (t *tasks) lastActive(ctx context.Context, cfg *config.Config, host *runner.Runner) (time.Time, bool) {
	store, err := t.sessions.Of(cfg)
	if err != nil {
		return time.Time{}, false
	}
	var started []string
	for _, source := range host.Sources() {
		started = append(started, source.Name)
	}
	recent, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), Limit: 1, ExcludeSources: started,
		IncludeArchived: true, IncludeHidden: true, IncludeChildren: true})
	if err != nil {
		return time.Time{}, false
	}
	if len(recent) == 0 {
		return time.Time{}, true
	}
	return recent[0].GetUpdated().AsTime(), true
}
