// Package msgraph manages Microsoft Graph authentication, subscription lifecycle, and encrypted webhook notification delivery.
package msgraph

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

// Want declares a Graph subscription requested by a feature for a profile.
type Want struct {
	// Unique owner identifier within the profile, e.g. "teams_pipeline:<resource>" or "webhook:<name>:<resource>".
	Owner string
	// Human-readable label shown in status and diagnostics.
	Title string
	// Relative Graph resource path, e.g. "communications/onlineMeetings/getAllTranscripts".
	Resource string
	// Change types to monitor; defaults to Graph's default for the resource when empty.
	Changes []string
	// Whether notifications include encrypted resource data.
	Data bool
}

// Registrant declares Microsoft Graph subscriptions required by a feature.
type Registrant interface {
	// Wants returns active subscriptions needed for cfg; must be fast and avoid I/O.
	Wants(cfg *config.Config) []Want
}

// Taker processes incoming notifications for its owned subscriptions.
type Taker interface {
	// Take handles verified, deduplicated notifications and lifecycle events. Returning an error causes Graph to retry delivery.
	Take(ctx context.Context, cfg *config.Config, owner string, notifications []graph.Notification) error
}

type Registry struct {
	registrants []Registrant
	// Parent Graph host when nested, or nil on the root host.
	host *Graph
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Graph host for a nested registry.
func (r *Registry) Host() *Graph {
	return r.host
}

// Wants returns all requested subscriptions across registrants in registration order.
func (r *Registry) Wants(cfg *config.Config) []Want {
	var wants []Want
	for _, registrant := range r.registrants {
		wants = append(wants, registrant.Wants(cfg)...)
	}
	return wants
}

// all flattens nested registries into a single slice of registrants.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// taker returns the Taker and Want matching owner in cfg.
func (r *Registry) taker(cfg *config.Config, owner string) (Taker, Want, bool) {
	for _, registrant := range r.all() {
		taker, ok := registrant.(Taker)
		for _, want := range registrant.Wants(cfg) {
			if want.Owner == owner {
				return taker, want, ok
			}
		}
	}
	return nil, Want{}, false
}

// Told reports a notification or subscription upkeep event for monitoring.
type Told struct {
	// Event category: notification, subscribed, renewed, removed, or failed.
	Kind string
	// Outcome for notifications (accepted, duplicate, refused, other, undecrypted) or feature name for upkeep.
	Outcome string
	Count   int
}

// Told event kinds emitted by Graph.
const (
	ToldNotification = "notification"
	ToldSubscribed   = "subscribed"
	ToldRenewed      = "renewed"
	ToldRemoved      = "removed"
	ToldFailed       = "failed"
)

// Counts tracks notification delivery outcomes per profile since process start.
type Counts struct {
	Accepted, Duplicates, Refused, Other, Undecrypted int64
	// Timestamp of the last accepted notification.
	Last time.Time
}

// inflight tracks active background lifecycle handlers for a profile so Stop and Watch can cancel and await them.
type inflight struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Graph coordinates Microsoft Graph API clients, subscription maintenance, and notification handling across profiles.
type Graph struct {
	Registry
	config *config.Config
	chats  *gateway.Gateway
	tokens *tokens

	mu sync.Mutex
	// Cached Microsoft identity signing keys and fetch timestamp.
	keys       graph.Keys
	keysAt     time.Time
	counts     map[string]*Counts
	told       atomic.Pointer[func(Told)]
	wake       chan struct{}
	owns       func(profile string) bool
	shifted    func() <-chan struct{}
	follows    map[string]func()
	lifecycles map[string]*inflight
	// Profiles stopped for move or deletion, active Serve calls per profile, and Watch teardown state.
	stopped map[string]bool
	serving map[string]int
	drained *sync.Cond
	closed  bool
}

func New(cfg *config.Config, chats *gateway.Gateway) *Graph {
	msgraphconfig.Register(cfg)
	g := &Graph{config: cfg, chats: chats, tokens: newTokens(), counts: map[string]*Counts{}, wake: make(chan struct{}, 1),
		follows: map[string]func(){}, lifecycles: map[string]*inflight{}, stopped: map[string]bool{}, serving: map[string]int{}}
	g.drained = sync.NewCond(&g.mu)
	g.Registry.host = g
	return g
}

// Scheduling binds the runner's schedule ownership check and shift channel so Graph reconciles only profiles
// owned by this process and reacts immediately when ownership changes. Pauses do not affect subscription maintenance:
// paused profiles still create and renew subscriptions, while incoming notifications are gated by recipients.
func (g *Graph) Scheduling(owns func(profile string) bool, shifted func() <-chan struct{}) {
	g.mu.Lock()
	g.owns, g.shifted = owns, shifted
	g.mu.Unlock()
}

// Register adds a registrant and binds nested registries to this Graph host.
func (g *Graph) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}

// Telling sets the callback used to forward telemetry events.
func (g *Graph) Telling(tell func(Told)) {
	g.told.Store(&tell)
}

func (g *Graph) tell(told Told) {
	if tell := g.told.Load(); tell != nil {
		(*tell)(told)
	}
}

// Wake triggers an immediate subscription reconciliation pass.
func (g *Graph) Wake() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// Counted returns per-profile notification counters since process start.
func (g *Graph) Counted() map[string]Counts {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]Counts{}
	for profile, counts := range g.counts {
		out[profile] = *counts
	}
	return out
}

// count increments notification counters and emits telemetry events.
func (g *Graph) count(profile string, received graph.Received, undecrypted int) {
	g.mu.Lock()
	counts := g.counts[profile]
	if counts == nil {
		counts = &Counts{}
		g.counts[profile] = counts
	}
	counts.Accepted += int64(received.Taken())
	counts.Duplicates += int64(received.Duplicates)
	counts.Refused += int64(received.Refused)
	counts.Other += int64(received.Other)
	counts.Undecrypted += int64(undecrypted)
	if received.Taken() > 0 {
		counts.Last = time.Now()
	}
	g.mu.Unlock()
	for outcome, n := range map[string]int{"accepted": received.Taken(), "duplicate": received.Duplicates, "refused": received.Refused,
		"other": received.Other, "undecrypted": undecrypted} {
		if n > 0 {
			g.tell(Told{Kind: ToldNotification, Outcome: outcome, Count: n})
		}
	}
}

// Used reports whether cfg has any active subscription wants or stored subscriptions.
func (g *Graph) Used(cfg *config.Config) bool {
	return len(g.Registry.Wants(cfg)) > 0 || len(g.Kept(cfg, "")) > 0
}

// Feature returns the feature prefix before the first colon in owner.
func Feature(owner string) string {
	feature, _, _ := strings.Cut(owner, ":")
	return feature
}
