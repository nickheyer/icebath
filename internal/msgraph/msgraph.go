// Package msgraph is icebath's one way to Microsoft Graph: the app registration a profile reaches it with (its own settings, otherwise the
// sign-in a chat app of the same organisation keeps), the subscriptions every feature asks for, made and renewed before Graph ends them and
// made again when Graph removes them, and the one receiver of the change notifications Graph posts, which checks each against the secret of
// its subscription, takes it once, decrypts the resource data it carries and hands it to the feature the subscription is for. The host
// names no feature: what a feature subscribes to and what it does with what comes is a registrant
package msgraph

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
)

// One subscription a feature keeps for a profile
type Want struct {
	// Who it is for, unique within the profile and the same from one look to the next, the feature first: "teams_pipeline:<resource>",
	// "webhook:<name>:<resource>"
	Owner string
	// What a user calls what it is for, such as "Teams meetings" or "the webhook mail"
	Title string
	// Resource of Graph as Graph names it, without Graph's address: communications/onlineMeetings/getAllTranscripts
	Resource string
	// Kinds of change it tells of, Graph's own choice for the resource when none
	Changes []string
	// The changed resource comes with each notification, encrypted for this computer
	Data bool
}

// A feature that keeps subscriptions of Microsoft Graph
type Registrant interface {
	// Subscriptions the feature keeps for the profile of the settings, none while it is off. Read quickly, no I/O
	Wants(cfg *config.Config) []Want
}

// Registrant that takes the notifications of its subscriptions
type Taker interface {
	// Takes the notifications of the subscription of the owner, each checked against its secret, taken once and its resource data
	// decrypted. The news that Graph removed it or could not deliver some of it among them, with Lifecycle set. An error is answered to
	// Graph as a failure, which posts them again later, so take quickly: Graph waits three seconds, and what takes longer goes on after
	Take(ctx context.Context, cfg *config.Config, owner string, notifications []graph.Notification) error
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Graph
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach Microsoft Graph
func (r *Registry) Host() *Graph {
	return r.host
}

// Subscriptions every registrant keeps for the profile of the settings, in the order they were registered
func (r *Registry) Wants(cfg *config.Config) []Want {
	var wants []Want
	for _, registrant := range r.registrants {
		wants = append(wants, registrant.Wants(cfg)...)
	}
	return wants
}

// Every registrant, those of nested registries in their place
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

// The registrant that keeps the owner's subscription for the profile now and takes its notifications, with what it wants of it; false
// when no registrant keeps one of the owner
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

// What happened at the receiver or the keeper, as monitoring is told it
type Told struct {
	// notification, subscribed, renewed, removed or failed
	Kind string
	// For a notification: what became of it, accepted, duplicate, refused, other or undecrypted. For the rest the resource's kind
	Outcome string
	Count   int
}

// Kinds of what happened
const (
	ToldNotification = "notification"
	ToldSubscribed   = "subscribed"
	ToldRenewed      = "renewed"
	ToldRemoved      = "removed"
	ToldFailed       = "failed"
)

// Counts of what the receiver took of a profile since this process started
type Counts struct {
	Accepted, Duplicates, Refused, Other, Undecrypted int64
	// When it last took a notification
	Last time.Time
}

// Microsoft Graph for every profile: the client of each app registration, the keeper of the subscriptions and the receiver of the
// notifications
type Graph struct {
	Registry
	config *config.Config
	chats  *gateway.Gateway
	tokens *tokens

	mu sync.Mutex
	// Signing keys of Microsoft's identity platform, and when they were fetched
	keys    graph.Keys
	keysAt  time.Time
	counts  map[string]*Counts
	told    atomic.Pointer[func(Told)]
	wake    chan struct{}
	keeping map[string]bool
}

func New(cfg *config.Config, chats *gateway.Gateway) *Graph {
	msgraphconfig.Register(cfg)
	g := &Graph{config: cfg, chats: chats, tokens: newTokens(), counts: map[string]*Counts{}, wake: make(chan struct{}, 1),
		keeping: map[string]bool{}}
	g.Registry.host = g
	return g
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (g *Graph) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}

// Hands over what tells monitoring what happened at the receiver and the keeper
func (g *Graph) Telling(tell func(Told)) {
	g.told.Store(&tell)
}

func (g *Graph) tell(told Told) {
	if tell := g.told.Load(); tell != nil {
		(*tell)(told)
	}
}

// Has the keeper look at the subscriptions of every profile now, such as after a feature asked for one
func (g *Graph) Wake() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// Counts of what the receiver took of each profile since this process started
func (g *Graph) Counted() map[string]Counts {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]Counts{}
	for profile, counts := range g.counts {
		out[profile] = *counts
	}
	return out
}

// Adds what a batch came to to the counts of the profile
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

// Whether any registrant keeps subscriptions of the profile now, or the profile keeps any still to be let go of
func (g *Graph) Used(cfg *config.Config) bool {
	return len(g.Registry.Wants(cfg)) > 0 || len(g.Kept(cfg, "")) > 0
}

// The feature an owner is of: the word before its first colon
func Feature(owner string) string {
	feature, _, _ := strings.Cut(owner, ":")
	return feature
}
