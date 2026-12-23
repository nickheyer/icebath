package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// The chat app service keeps two timers of its own beside the connection pass: the hourly pass that forgets chat routes nobody used
// for longer than the retention, and the refresh that keeps the model catalogs a model list reads current. Each waits on its timer and
// on the service's context, and ends with it.

const (
	// housekeepFirst is how long after the service starts the first housekeeping pass runs, once the connections have settled.
	housekeepFirst = time.Minute
	// housekeepEvery is the time between housekeeping passes.
	housekeepEvery = time.Hour
	// pruneBatch caps the idle routes one pass reads per profile, oldest first; the next pass takes the rest.
	pruneBatch = 500
	// refreshFirst is how long after the service starts the model catalogs are first fetched again.
	refreshFirst = 30 * time.Second
	// refreshLeast is the shortest time between two catalog refreshes, whatever the cache duration says.
	refreshLeast = time.Minute
	// refreshLimit bounds one profile's catalog refresh, so an address that never answers cannot hold the others back.
	refreshLimit = 2 * time.Minute
)

// Catalogs is the model catalog host whose cached catalogs the chat app service fetches again as they age.
type Catalogs interface {
	// RefreshCatalogs fetches every model catalog that applies to the profile's providers again.
	RefreshCatalogs(ctx context.Context, cfg *config.Config) error
	// RefreshDev fetches the model registry again unless fetching it is turned off.
	RefreshDev(cfg *config.Config) error
}

// Refreshing hands the gateway the model catalog host. While chat apps run, its catalogs are fetched again once per cache duration, so
// a model list opened from a chat never waits on, or shows, a catalog that aged out because nobody opened one.
func (g *Gateway) Refreshing(catalogs Catalogs) {
	g.mu.Lock()
	g.catalogs = catalogs
	g.mu.Unlock()
}

// watchers starts the service's own timers, which stop when ctx ends.
func (g *Gateway) watchers(ctx context.Context) {
	g.background(func() { g.housekeeping(ctx) })
	g.mu.Lock()
	catalogs := g.catalogs
	g.mu.Unlock()
	if catalogs != nil {
		g.background(func() { g.refreshing(ctx, catalogs) })
	}
}

// housekeeping runs the housekeeping pass a minute after the service starts and every hour after that, until ctx ends.
func (g *Gateway) housekeeping(ctx context.Context) {
	timer := time.NewTimer(housekeepFirst)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		g.prune(ctx)
		timer.Reset(housekeepEvery)
	}
}

// refreshing fetches the model catalogs of every profile served here again, first shortly after the service starts and then once per
// cache duration of the profile that keeps them the shortest, until ctx ends.
func (g *Gateway) refreshing(ctx context.Context, catalogs Catalogs) {
	timer := time.NewTimer(refreshFirst)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		var next time.Duration
		for _, profile := range g.runner.Scheduled() {
			cfg := g.settings(profile)
			bounded, cancel := context.WithTimeout(ctx, refreshLimit)
			err := errors.Join(catalogs.RefreshCatalogs(bounded, cfg), catalogs.RefreshDev(cfg))
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Debug().Str("profile", profile).Err(err).Msg("Could not refresh the model catalogs; the cached copies stay in use")
			}
			kept := max(time.Duration(cfg.GetInt(modelsconfig.KeptFor))*time.Minute, refreshLeast)
			if next == 0 || kept < next {
				next = kept
			}
		}
		if next == 0 {
			next = modelsconfig.DefaultKeptFor * time.Minute
		}
		timer.Reset(next)
	}
}

// savedRoute is what a stored routing row says about its route, read without loading the route.
type savedRoute struct {
	Session string `json:"session_id"`
	Chat    struct {
		ID string `json:"id"`
	} `json:"chat"`
	Suspended     bool      `json:"suspended"`
	ResumePending time.Time `json:"resume_pending_at"`
}

// prune forgets, for every profile served here, the chat routes nobody wrote for longer than the retention: the saved link between a
// chat and its session goes, in the store and in memory, while the session stays in the history. A message on that chat later finds
// its session again or starts a new one. A route is kept while it is suspended, waits on an interrupted reply, has a reply running,
// a prompt or a question open, a delivery still owed, or background commands running for its session.
func (g *Gateway) prune(ctx context.Context) {
	if g.runner == nil {
		return
	}
	for _, profile := range g.runner.Scheduled() {
		if ctx.Err() != nil {
			return
		}
		cfg := g.settings(profile)
		days := cfg.GetInt(gatewayconfig.RouteDays)
		if days <= 0 {
			continue
		}
		dropped, err := g.pruned(ctx, cfg, time.Now().AddDate(0, 0, -days))
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("Could not forget idle chat routes")
			continue
		}
		if dropped > 0 {
			log.Info().Str("profile", profile).Int("routes", dropped).Int("days", days).Msg("Forgot chat routes nobody used for the retention")
		}
	}
}

// pruned drops the routes of cfg's profile last written before cutoff and returns how many went.
func (g *Gateway) pruned(ctx context.Context, cfg *config.Config, cutoff time.Time) (int, error) {
	store, err := g.store(cfg)
	if err != nil {
		return 0, err
	}
	aging, ok := store.(sessions.RouteAging)
	if !ok {
		return 0, nil
	}
	idle, err := aging.IdleRoutes(ctx, cutoff, pruneBatch)
	if err != nil || len(idle) == 0 {
		return 0, err
	}
	var apps []string
	for _, platform := range g.Platforms(cfg) {
		apps = append(apps, platform.Name)
	}
	live := store.Coordination().ActiveTurnLeases(ctx, cfg.Profile())
	own := sessions.ChatNamespace(cfg.Profile())
	dropped := 0
	for _, row := range idle {
		if ctx.Err() != nil {
			return dropped, ctx.Err()
		}
		// The routing table also keeps chat settings and context under other scopes, which are no routes.
		if !slices.Contains(apps, row.Scope) || len(row.Key) <= len(own) || row.Key[:len(own)] != own {
			continue
		}
		var saved savedRoute
		if json.Unmarshal([]byte(row.Entry), &saved) != nil || saved.Session == "" || saved.Chat.ID == "" {
			continue
		}
		if saved.Suspended || !saved.ResumePending.IsZero() || slices.Contains(live, saved.Session) {
			continue
		}
		if g.terminal != nil && g.terminal.Jobs.Running(saved.Session) {
			continue
		}
		g.mu.Lock()
		loaded := g.routes[row.Key]
		g.mu.Unlock()
		if loaded != nil && !loaded.prunable(cutoff) {
			continue
		}
		gone, err := aging.DropIdleRoute(ctx, row)
		if err != nil {
			return dropped, err
		}
		if !gone {
			continue
		}
		dropped++
		if loaded != nil {
			g.evict(ctx, cfg, row.Key, loaded, cutoff)
		}
	}
	return dropped, nil
}

// prunable reports whether a loaded route has nothing in flight and saw no message since cutoff.
func (r *route) prunable(cutoff time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.moved == "" && !r.Suspended && r.ResumePending.IsZero() && !r.busy && r.asking == nil && len(r.prompted) == 0 &&
		len(r.prompts) == 0 && r.Partly == nil && r.behind.IsZero() && r.Updated.Before(cutoff)
}

// evict takes a route whose stored row was dropped out of memory and stops following its session. A message that reached the route
// between the check and the drop keeps it: the route goes back and is saved again.
func (g *Gateway) evict(ctx context.Context, cfg *config.Config, key string, r *route, cutoff time.Time) {
	g.mu.Lock()
	if g.routes[key] == r {
		delete(g.routes, key)
	}
	g.mu.Unlock()
	if !r.prunable(cutoff) {
		g.mu.Lock()
		kept := g.routes[key] == nil
		if kept {
			g.routes[key] = r
		}
		g.mu.Unlock()
		if kept {
			if err := g.save(ctx, cfg, r); err != nil {
				log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Could not save a chat route that was used while it was being forgotten")
			}
		}
		return
	}
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	g.mu.Lock()
	f := g.follows[session]
	if f != nil && f.route == r {
		delete(g.follows, session)
	} else {
		f = nil
	}
	g.mu.Unlock()
	if f != nil {
		f.cancel()
	}
}
