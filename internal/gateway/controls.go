package gateway

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// controls holds the state behind the chat controls people use from a chat: mute records per bot profile (mute.go), chat apps whose
// reconnection was paused (platforms.go), the server restart /restart runs, and when chats were last told that the profile their
// messages route to is unavailable (parked.go).
type controls struct {
	mu sync.Mutex
	// When each chat was last told that a profile its messages route to is unavailable.
	told map[routeNotice]time.Time
	// Mute records read from each bot profile's file, keyed by profile.
	mutes map[string]*muteBook
	// Chat apps whose reconnection attempts are paused for their current failure.
	paused map[linkKey]pauseMark
	// Server restart handed over by the kernel, or nil when this server cannot restart itself.
	restart Restarter
	// Carrier of the chat app list and pairing change signals clients watch, nil until Changing.
	changes *hooks.Changes
	// Listeners told the profile whenever one of its chat app connections changes state, by the ID Listen gave each.
	listeners map[int]func(profile string)
	listened  int
}

// Changing hands over the carrier the gateway raises chat app list changes on, and its pairing store pairing changes, so clients fetch
// them again instead of polling.
func (g *Gateway) Changing(changes *hooks.Changes) {
	g.controls.mu.Lock()
	g.controls.changes = changes
	g.controls.mu.Unlock()
	g.access.Changing(changes)
}

// Listen calls fn with the profile whenever one of its chat app connections changes state: it starts connecting or reconnecting,
// connects, fails, has its reconnection paused, or is stopped or removed. It returns the function that stops the calls. fn runs on the
// goroutine making the change, possibly while that connection is locked, so it must return at once and must not call into the gateway.
func (g *Gateway) Listen(fn func(profile string)) (stop func()) {
	g.controls.mu.Lock()
	defer g.controls.mu.Unlock()
	g.controls.listened++
	id := g.controls.listened
	if g.controls.listeners == nil {
		g.controls.listeners = map[int]func(profile string){}
	}
	g.controls.listeners[id] = fn
	return func() {
		g.controls.mu.Lock()
		defer g.controls.mu.Unlock()
		delete(g.controls.listeners, id)
	}
}

// platformsMoved tells clients watching the chat app lists of profiles, and the gateway's own listeners, that they moved: a connection
// came up, failed, or was removed, a new connection was configured, or reconnecting was paused.
func (g *Gateway) platformsMoved(profiles ...string) {
	g.controls.mu.Lock()
	changes := g.controls.changes
	ids := slices.Sorted(maps.Keys(g.controls.listeners))
	listeners := make([]func(profile string), 0, len(ids))
	for _, id := range ids {
		listeners = append(listeners, g.controls.listeners[id])
	}
	g.controls.mu.Unlock()
	for _, profile := range profiles {
		changes.Raise(hooks.Change{Topic: hooks.ChangedPlatforms, Profile: profile})
		for _, fn := range listeners {
			fn(profile)
		}
	}
}

// RestartAsk is a /restart someone sent: the profile it came from, who sent it, and the chat to tell once icebath is back (App and
// Chat are empty when it came from a local session).
type RestartAsk struct {
	Profile, App string
	Chat         Chat
	By           string
	// Planned marks the coming process stop as a planned restart, so chats with work in progress are told icebath is restarting
	// rather than shutting down (Halting). The restarter calls it just before the stop begins, never when it refuses.
	Planned func()
	// Unplanned undoes what Planned recorded when the service manager refused the restart after Planned ran (restart.go).
	Unplanned func()
	// Now restarts at once and stops the work in progress; Cancel cancels a restart that is still waiting (/restart now, /restart cancel).
	Now, Cancel bool
	// Ack delivers the acknowledgement to the asking chat before the stop begins and reports whether it arrived; nil for a local session,
	// whose answer goes back as the reply.
	Ack func(ctx context.Context, text string) bool
	// Tell reports a later failure of the restart, or its cancellation, to the chat or session that asked.
	Tell func(text string)
}

// Restarter restarts this icebath server in the way its service manager or launcher supports, after the replies in progress finish,
// and returns a sentence for the person who asked.
type Restarter func(ctx context.Context, ask RestartAsk) (string, error)

// Restarting hands over the server restart that /restart runs.
func (g *Gateway) Restarting(restart Restarter) {
	g.controls.mu.Lock()
	defer g.controls.mu.Unlock()
	g.controls.restart = restart
}
