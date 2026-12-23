package gateway

import (
	"errors"
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// A chat app that drops is connected again by a new Link, built by the connection pass once the retry is due. What the dropped link
// knew goes to the new one, so the outage costs nothing but time: the IDs of the messages it already took (a chat app that replays
// recent messages after a reconnect is not answered twice), the messages still waiting in its chat lanes, and the record of the outage
// itself, which decides when the chat app is flagged as needing attention.

// Contended wraps a connection error saying another program is using the same account's connection, such as a second client
// polling one bot token. Reconnecting at once would only take the connection from that program in turns, so the link waits longer
// each time and, when the other program is still there after the last wait, stops reconnecting and asks for attention.
type Contended struct {
	Err error
}

func (c *Contended) Error() string { return c.Err.Error() }

func (c *Contended) Unwrap() error { return c.Err }

// Contend marks err as saying another program holds the account's connection. It returns nil for a nil err.
func Contend(err error) error {
	if err == nil {
		return nil
	}
	return &Contended{Err: err}
}

// Stopped wraps a configuration or prerequisite error that will not clear until settings change or a reconnect is requested.
type Stopped struct {
	Err error
}

func (s *Stopped) Error() string { return s.Err.Error() }

func (s *Stopped) Unwrap() error { return s.Err }

// Stop marks err as a non-retryable configuration error so the link stops reconnecting until settings change or someone asks.
func Stop(err error) error {
	if err == nil {
		return nil
	}
	return &Stopped{Err: err}
}

// contendedWaits are the waits before reconnecting an account another program holds: usually icebath's own earlier connection is
// still open on the chat app's side, which the chat app ends by itself.
var contendedWaits = [...]time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

const (
	// contendedEpisode is how long after the last contended drop a new one starts counting again: a reconnect that held that long
	// healed it.
	contendedEpisode = 30 * time.Minute
	// suspendGap is how far past its time a retry may run before the overrun is taken for a computer that was asleep, or a paused
	// reconnection, and left out of how long the chat app has been failing.
	suspendGap = time.Minute
)

// outage is what a link knows about the failures since it last connected, kept across the links that retry the connection.
type outage struct {
	// since is when the first attempt of this run of failures failed, moved forward by time the computer slept, or zero while connected.
	since time.Time
	// alerted is set once the profile was told that the chat app needs attention, so it hears it once per outage.
	alerted bool
	// strikes counts contended drops of this episode, and struck is when the last one happened.
	strikes int
	struck  time.Time
	// parked is set once the link stops reconnecting until settings change or someone asks: a given-up contended account, a Stop error,
	// or an access refusal
	parked bool
}

// contend counts one more contended drop and returns how long to wait before reconnecting, or reports that the link gives up.
// Caller must hold l.mu.
func (l *Link) contend(now time.Time) (wait time.Duration, parked bool) {
	if now.Sub(l.outage.struck) > contendedEpisode {
		l.outage.strikes = 0
	}
	l.outage.strikes, l.outage.struck = l.outage.strikes+1, now
	if l.outage.strikes <= len(contendedWaits) {
		return contendedWaits[l.outage.strikes-1], false
	}
	l.outage.strikes = 0
	return 0, true
}

// parked reports whether the link stopped reconnecting until settings change or someone asks: a given-up contended account, a Stop error,
// or an access refusal.
func (l *Link) parked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.outage.parked
}

// attention reports whether the link has failed for longer than the reconnect alert time, or stopped reconnecting for a given-up
// contended account, a Stop error, or an access refusal. Caller must hold l.mu.
func (l *Link) attention(now time.Time) bool {
	if l.outage.parked {
		return true
	}
	after := l.Config.GetDuration(gatewayconfig.ReconnectAttention)
	return after > 0 && l.state == Failed && !l.outage.since.IsZero() && now.Sub(l.outage.since) >= after
}

// alert tells the profile once per outage that the chat app needs attention. Caller must hold l.mu.
func (l *Link) alert(now time.Time) {
	if l.host == nil || l.outage.alerted || !l.attention(now) {
		return
	}
	l.outage.alerted = true
	said := l.Platform.Title + " has not connected for " + strs.About(now.Sub(l.outage.since)) + ". " + strs.Full(l.problem) +
		" icebath keeps trying. See /chatapps, or check its settings with /settings " + gatewayconfig.Platform(l.Platform.Name) + "."
	if l.outage.parked {
		said = strs.Full(l.problem)
	}
	host, profile := l.host, l.Profile()
	l.Log().Error().Str("problem", l.problem).Msg("Chat app needs attention")
	host.background(func() { host.sessions.TellIn(profile, said) })
}

// recovered ends the outage when the link connects, and tells the profile when it had been told the chat app needed attention.
// Caller must hold l.mu.
func (l *Link) recovered(now time.Time) {
	was := l.outage
	// A contended episode outlives the connection that ends one drop: the other program takes the account back after the link
	// connects, so its drops keep counting until one connection holds for the episode time (contend).
	l.outage = outage{strikes: was.strikes, struck: was.struck}
	if l.host == nil || !was.alerted || was.since.IsZero() {
		return
	}
	host, profile := l.host, l.Profile()
	said := l.Platform.Title + " is connected again after " + strs.About(now.Sub(was.since)) + "."
	host.background(func() { host.sessions.TellIn(profile, said) })
}

// slept leaves time the retry overran out of the outage: a retry that runs long after it was due waited on a sleeping computer or a
// paused reconnection, not on a chat app icebath watched fail. Caller must hold l.mu.
func (l *Link) slept(now time.Time) {
	if l.next.IsZero() || l.outage.since.IsZero() {
		return
	}
	if overrun := now.Sub(l.next); overrun > suspendGap {
		l.outage.since = l.outage.since.Add(overrun)
	}
}

// handOver gives next, the link that retries this one's connection, what this link knows: the retry count, the account conflict it
// met, the outage record, the IDs of the messages it took, and every message still waiting here, which next handles once it is
// connected. It must run before this link closes, which would report the waiting messages as never reached.
func (l *Link) handOver(next *Link) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next.tries, next.refused, next.outage = l.tries, l.refused, l.outage
	// The account stays locked through the wait and the retry, so no other profile takes the same bot meanwhile (accounts.go).
	next.account, next.owned = l.account, l.owned
	l.account, l.owned = nil, ""
	next.seen, next.taken = append([]string(nil), l.seen...), append([]string(nil), l.taken...)
	next.held = append(next.held, l.held...)
	l.held = nil
	for lane, queue := range l.lanes {
		next.held = append(next.held, queue...)
		// The lane keeps its key, so the goroutine working through it ends by itself on finding it empty.
		l.lanes[lane] = queue[:0]
	}
}

// adopt hands the messages an earlier link of this connection left waiting to this link's chat lanes, in the order they arrived, with
// every message this link received behind them since (Receive). Their IDs are already among the taken ones, so they bypass the repeat
// check. They reach their lanes in one step, so a message that arrives meanwhile is never placed between them.
func (l *Link) adopt() {
	l.mu.Lock()
	var idle []string
	for _, message := range l.held {
		if lane, free := l.laned(message); free {
			idle = append(idle, lane)
		}
	}
	l.held = nil
	l.mu.Unlock()
	for _, lane := range idle {
		l.work(lane)
	}
}

// unreached reports every message still held for a later connection as never having reached its session, when the link closes for good.
func (l *Link) unreached() {
	l.mu.Lock()
	held := l.held
	l.held = nil
	l.mu.Unlock()
	for i := range held {
		held[i].take(errUnreached)
	}
}

// freed makes every connection to platform that lost its account to another profile due at once, when a link lets an account go:
// the profile that was refused connects without waiting out the rest of its retry time.
func (g *Gateway) freed(platform string) {
	g.mu.Lock()
	var refused []*Link
	for key, link := range g.links {
		if key.platform == platform {
			refused = append(refused, link)
		}
	}
	up := g.up
	g.mu.Unlock()
	if !up {
		return
	}
	woke := false
	now := time.Now()
	for _, link := range refused {
		link.mu.Lock()
		if link.state == Failed && link.refused.ID != "" && link.next.After(now) {
			link.next, woke = now, true
		}
		link.mu.Unlock()
	}
	if woke {
		g.Keep()
	}
}

// givenUp words the problem of a link that stops reconnecting an account another program keeps.
func givenUp(title string, err error) error {
	return errors.New(title + " is in use elsewhere: another program, on another computer or left running on this one, kept its " +
		"connection through " + strs.Count(len(contendedWaits), "reconnect") + ". Stop that program, then reconnect " + title +
		" with /platforms resume or from the chat app list. " + strs.Full(err.Error()))
}
