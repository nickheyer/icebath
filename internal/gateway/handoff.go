package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Handoff moves a local interactive session to a chat app home chat, returning a status message for the user.
func (g *Gateway) Handoff(ctx context.Context, cfg *config.Config, session, app string) (string, error) {
	store, err := g.store(cfg)
	if err != nil {
		return "", err
	}
	held, err := profiled(ctx, store, cfg, session)
	if err != nil {
		return "", err
	}
	if g.unattended(cfg, sessions.Surface(held)) {
		return "", errors.New("Only a session of an icebath client can be moved to a chat app. Run /handoff <app> in a session of your " +
			"icebath client.")
	}
	platform, ok := g.Platform(cfg, app)
	switch {
	case strings.TrimSpace(app) == "":
		var names []string
		for _, each := range g.Platforms(cfg) {
			if g.wanted(cfg, each) {
				names = append(names, each.Name)
			}
		}
		if len(names) == 0 {
			return "", errors.New("No chat app is turned on and set up for this profile. /chatapps shows each chat app and what it needs, " +
				"then run /handoff <app>.")
		}
		return "", fmt.Errorf("Specify a chat app after /handoff: %s.", strs.Or(names))
	case !ok:
		return "", fmt.Errorf("No chat app named %s exists. /chatapps lists them.", app)
	case !g.wanted(cfg, platform):
		if why := Unready(cfg, platform); why != "" {
			return "", errors.New(why)
		}
		carrier, _ := g.carrier(cfg)
		return "", errors.New(carriedOff(cfg, carrier, platform, "hand a session to it"))
	}
	home, err := g.address(cfg, platform, "")
	if err != nil {
		return "", fmt.Errorf("%s has no home chat configured. Send /sethome in a %s chat, or set it with /settings %s first.", platform.Title,
			platform.Title, gatewayconfig.Home(platform.Name))
	}
	// A profile using another profile's account hands sessions only to a home chat that account's routes send to it (profiles.go borrows).
	if link, held := g.linked(cfg.Profile(), platform.Name); held && !g.borrows(link, home) {
		return "", errBorrowed(link)
	}
	if err := g.requested(ctx, cfg, store, session, platform); err != nil {
		return "", err
	}
	// Takeover is immediate when this process owns the connection, or another connected process picks it up otherwise.
	if link, held := g.linked(cfg.Profile(), platform.Name); held {
		if _, err := link.connection(); err == nil {
			return "Moved to " + platform.Title + ". The session will continue in your home chat within a few seconds; messages " +
				"typed here will no longer be sent.", nil
		}
	}
	// Release the session locally so the connected icebath process can acquire it.
	if agent, ok := g.agent(); ok {
		if err := agent.Release(ctx, session); err != nil {
			return "", err
		}
	}
	return "Moved to " + platform.Title + ". The session will continue in your home chat once an icebath process connected to " +
		platform.Title + " picks it up (within a few seconds if running, or when one connects). After that, messages typed here " +
		"will not be sent.", nil
}

// profiled returns session from store when it belongs to cfg's profile. A session of another profile is reported as not found, so
// a client of one profile can neither move nor read the handoff of another profile's session.
func profiled(ctx context.Context, store sessions.Store, cfg *config.Config, session string) (*sessionsv1.Session, error) {
	held, err := store.Get(ctx, session)
	if err != nil {
		return nil, err
	}
	if held.GetProfile() != cfg.Profile() {
		return nil, sessions.ErrNotFound
	}
	return held, nil
}

// HandoffStatus is where a session's latest handoff stands: an empty State means none was requested.
type HandoffStatus struct {
	State authority.HandoffStatus
	// App is the chat app the handoff targets, and Error says why a failed handoff failed.
	App, Error string
}

// Handing returns the handoff state of session in cfg's profile.
func (g *Gateway) Handing(ctx context.Context, cfg *config.Config, session string) (HandoffStatus, error) {
	store, err := g.store(cfg)
	if err != nil {
		return HandoffStatus{}, err
	}
	if _, err := profiled(ctx, store, cfg, session); err != nil {
		return HandoffStatus{}, err
	}
	state := store.Coordination().Handoff(ctx, session)
	if state == nil {
		return HandoffStatus{}, nil
	}
	return HandoffStatus{State: state.State, App: state.Platform, Error: state.Error}, nil
}

// handoffGaveUp is the reason recorded when a client stops waiting for a handoff without naming one.
const handoffGaveUp = "No icebath process connected to the chat app claimed the handoff in time. Check that one is running and " +
	"connected, then run /handoff again."

// AbandonHandoff fails session's handoff if no process has claimed it yet, recording reason (handoffGaveUp when empty). A claimed
// handoff belongs to the process moving it, so it is left alone and failed reports false. It returns the handoff state after the call.
func (g *Gateway) AbandonHandoff(ctx context.Context, cfg *config.Config, session, reason string) (bool, HandoffStatus, error) {
	store, err := g.store(cfg)
	if err != nil {
		return false, HandoffStatus{}, err
	}
	if _, err := profiled(ctx, store, cfg, session); err != nil {
		return false, HandoffStatus{}, err
	}
	reason = authority.HandoffError(cmp.Or(strings.TrimSpace(reason), handoffGaveUp))
	failed, err := store.Coordination().FailHandoff(ctx, session, reason, []authority.HandoffStatus{authority.HandoffPending})
	if err != nil {
		return false, HandoffStatus{}, err
	}
	now, err := g.Handing(ctx, cfg, session)
	return failed, now, err
}

// unattended reports whether source starts sessions automatically (a chat app or runner source such as cron or webhook).
func (g *Gateway) unattended(cfg *config.Config, source string) bool {
	if _, chat := g.Platform(cfg, source); chat {
		return true
	}
	return g.runner != nil && slices.ContainsFunc(g.runner.Sources(), func(s runner.Source) bool { return strings.EqualFold(s.Name, source) })
}

// User-facing errors returned when store state prevents handing off a session.
const (
	handoffBusy = "Cannot move the session while a reply, summary, or background task is active. Run /handoff again " +
		"once that work finishes."
	handoffCutOff = "Cannot move the session because its last reply was interrupted when icebath stopped. Send /continue to " +
		"resume it or /discard to drop it, then run /handoff again."
)

// requested registers a pending handoff in the session store, replacing any unclaimed handoff to a different app.
func (g *Gateway) requested(ctx context.Context, cfg *config.Config, store sessions.Store, session string, platform Platform) error {
	coordination := store.Coordination()
	for range 2 {
		armed, err := coordination.RequestHandoff(ctx, session, platform.Name, true)
		if err != nil {
			return handoffRefusal(err)
		}
		if armed {
			return nil
		}
		state := coordination.Handoff(ctx, session)
		switch {
		case state == nil:
			return sessions.ErrNotFound
		case state.State == authority.HandoffPending && state.Platform == platform.Name:
			return nil
		case state.State == authority.HandoffPending:
			// If a concurrent claim won, the next iteration sees HandoffRunning.
			replaced := "Replaced by a handoff request to " + platform.Title + "."
			if _, err := coordination.FailHandoff(ctx, session, replaced, []authority.HandoffStatus{authority.HandoffPending}); err != nil {
				return err
			}
		case state.State == authority.HandoffRunning:
			title := state.Platform
			if moving, ok := g.Platform(cfg, state.Platform); ok {
				title = moving.Title
			}
			return fmt.Errorf("This session is moving to %s right now. Wait until it continues there, then run /handoff again if you "+
				"want to move it elsewhere.", title)
		case state.State.Requestable():
			// Previous handoff settled concurrently; retry.
		}
	}
	return errors.New("The session's handoff state changed concurrently, so it was not moved. Run /handoff again.")
}

// handoffRefusal translates store handoff contention errors into user-facing instructions.
func handoffRefusal(err error) error {
	unsettled, ok := errors.AsType[*fault.HandoffUnsettled](err)
	switch {
	case !ok:
		return err
	case unsettled.Reason == fault.ReasonUnknownExecution:
		return errors.New(handoffCutOff)
	}
	return errors.New(handoffBusy)
}

// SetHome sets the current chat as the home chat for its platform.
func (g *Gateway) SetHome(ctx context.Context, cfg *config.Config, session string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	platform := link.Platform
	address, named := strings.CutPrefix(target(platform, r.chat()), platform.Name+":")
	if !named || address == "" {
		return "", fmt.Errorf("%s cannot address this chat for deliveries, so it cannot be the home chat. Set Home chat in /settings "+
			"chat apps.", platform.Title)
	}
	if err := link.Config.Change(gatewayconfig.Home(platform.Name), address); err != nil {
		return "", fmt.Errorf("Could not update the %s home chat. %s", platform.Title, strs.Full(err.Error()))
	}
	return "This chat is now the " + platform.Title + " home chat: scheduled jobs and webhooks delivering to " + platform.Title +
		" without a specific chat will post here.", nil
}

// Reclaim interrupted handoffs once per connection and execute pending handoffs for this profile.
func (g *Gateway) handed(ctx context.Context, link *Link) {
	if _, err := link.connection(); err != nil {
		return
	}
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	coordination := store.Coordination()
	// Reclaim handoffs claimed by dead processes once per connection lifetime.
	since := link.standing()
	link.mu.Lock()
	fresh := !link.reclaimed.Equal(since)
	link.reclaimed = since
	link.mu.Unlock()
	if fresh {
		g.stranded(ctx, link, store)
	}
	// Claim only handoffs belonging to this connection's profile.
	waiting := coordination.PendingHandoffs(ctx, link.Profile())
	if !slices.ContainsFunc(waiting, func(pending authority.PendingHandoff) bool { return pending.Platform == link.Platform.Name }) {
		return
	}
	claimed, err := coordination.ClaimHandoffs(ctx, link.Profile(), link.Platform.Name)
	switch {
	case errors.Is(err, sessions.ErrNoProcess):
		link.Log().Debug().Msg("Deferring pending handoffs to an icebath process with a process key")
		return
	case err != nil:
		link.Log().Warn().Err(err).Msg("Could not claim pending handoffs")
		return
	}
	for _, id := range claimed {
		g.takeOver(ctx, link, store, id)
	}
}

// stranded recovers handoffs claimed by dead processes, requeuing unstarted handoffs and failing partially completed handoffs.
func (g *Gateway) stranded(ctx context.Context, link *Link, store sessions.Store) {
	failure := "The icebath process moving this session to " + link.Platform.Title + " stopped mid-handoff. Check the home chat there, and if " +
		"it is not there, run /handoff " + link.Platform.Name + " again."
	reclaim := store.Coordination().ReclaimHandoffs(ctx, link.Profile(), link.Platform.Name, failure)
	if len(reclaim.Requeued) > 0 {
		link.Log().Info().Int("sessions", len(reclaim.Requeued)).Msg("Requeued pending handoffs from stopped icebath process")
	}
	for _, id := range reclaim.Failed {
		name := "Session " + id
		if session, err := store.Get(ctx, id); err == nil {
			name = titled(session)
		}
		link.Log().Warn().Str("session", id).Msg("Partially completed handoff from stopped icebath process failed")
		g.sessions.TellIn(link.Profile(), "Could not move session "+name+" to "+link.Platform.Title+". "+failure)
	}
}

// takeOver executes a claimed handoff to the app's home chat, retrying transient contention until handoffWait.
func (g *Gateway) takeOver(ctx context.Context, link *Link, store sessions.Store, id string) {
	coordination := store.Coordination()
	session, err := store.Get(ctx, id)
	if errors.Is(err, sessions.ErrNotFound) {
		// Session was deleted after being claimed.
		link.handedOver(id)
		return
	}
	if err == nil {
		err = coordination.CheckHandoffSettled(ctx, id)
	}
	if err == nil {
		err = g.adopt(ctx, link, store, session)
	}
	waits := err != nil && handoffWaits(err)
	if err != nil && (ctx.Err() != nil || waits && link.awaiting(id)) {
		if err := coordination.ReturnHandoff(context.WithoutCancel(ctx), id); err != nil {
			link.Log().Warn().Str("session", id).Err(err).Msg("Could not return pending handoff to queue")
		}
		return
	}
	link.handedOver(id)
	if err == nil {
		g.endHandoff(ctx, link, id, "", nil)
		return
	}
	failure := strs.Full(handoffRefusal(err).Error())
	name := "Session " + id
	if session != nil {
		name = titled(session)
	}
	g.sessions.TellIn(link.Profile(), "Could not move session "+name+" to "+link.Platform.Title+". "+failure)
	// Only fail the handoff if this process still owns the running claim.
	var only []authority.HandoffStatus
	if waits {
		only = []authority.HandoffStatus{authority.HandoffRunning}
	}
	g.endHandoff(ctx, link, id, failure, only)
}

// handoffWaits reports whether err represents transient contention that should be retried on the next poll.
func handoffWaits(err error) bool {
	if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
		return true
	}
	if unsettled, ok := errors.AsType[*fault.HandoffUnsettled](err); ok {
		return unsettled.Reason == fault.ReasonSessionBusy
	}
	return errors.Is(err, fault.ErrTransient)
}

// handoffRetry is the backoff interval when retrying a failed handoff completion write.
const handoffRetry = 5 * time.Second

// endHandoff records handoff completion or failure, retrying in the background until saved or shutdown.
func (g *Gateway) endHandoff(ctx context.Context, link *Link, id, failure string, only []authority.HandoffStatus) {
	write := func() error {
		store, err := g.store(link.Config)
		if err != nil {
			return err
		}
		quiet := context.WithoutCancel(ctx)
		if failure == "" {
			return store.Coordination().CompleteHandoff(quiet, id)
		}
		_, err = store.Coordination().FailHandoff(quiet, id, failure, only)
		return err
	}
	err := write()
	if err == nil {
		return
	}
	link.Log().Warn().Str("session", id).Err(err).Msg("Could not record handoff completion status, will retry")
	g.background(func() {
		for {
			timer := time.NewTimer(handoffRetry)
			select {
			case <-g.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if write() == nil {
				return
			}
		}
	})
}

// handoffWait is how long a claimed handoff waits for local session release or active work to finish.
const handoffWait = time.Minute

// forget removes a route from memory and the store after a failed handoff.
func (g *Gateway) forget(ctx context.Context, store sessions.Store, link *Link, r *route) {
	g.mu.Lock()
	if g.routes[r.Key] == r {
		delete(g.routes, r.Key)
	}
	g.mu.Unlock()
	if err := store.DeleteRoute(context.WithoutCancel(ctx), r.Platform, r.Key); err != nil {
		link.Log().Warn().Err(err).Msg("Could not delete route after failed handoff")
	}
}

// awaiting reports whether session is still within the handoffWait retry window.
func (link *Link) awaiting(session string) bool {
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.awaited == nil {
		link.awaited = map[string]time.Time{}
	}
	first, seen := link.awaited[session]
	if !seen {
		link.awaited[session] = time.Now()
		return true
	}
	return time.Since(first) < handoffWait
}

// handedOver clears the handoffWait deadline tracking for session.
func (link *Link) handedOver(session string) {
	link.mu.Lock()
	defer link.mu.Unlock()
	delete(link.awaited, session)
}

// adopt binds session to the platform's home chat (creating a thread when supported) and announces it.
func (g *Gateway) adopt(ctx context.Context, link *Link, store sessions.Store, session *sessionsv1.Session) error {
	chat, err := g.address(link.Config, link.Platform, "")
	if err != nil {
		return err
	}
	if !g.borrows(link, chat) {
		return errBorrowed(link)
	}
	conn, err := link.connection()
	if err != nil {
		return err
	}
	// Fetch full chat metadata and resolve or create any named topic.
	if describer, ok := conn.(Describer); ok {
		if known, err := describer.Describe(ctx, chat.ID); err == nil {
			// Preserve an explicit thread ID on the home chat.
			if chat.Thread != "" || known.Thread == "" {
				known.Thread = chat.Thread
			}
			chat = merged(chat, known)
		}
	}
	if chat.Kind == "" {
		chat.Kind = Direct
	}
	if chat, err = g.named(ctx, link, chat); err != nil {
		return err
	}
	started := ""
	if threader, ok := conn.(Threader); ok && chat.Thread == "" {
		name := terminal.RedactChat(link.Config, strs.Line(titled(session)))
		if thread, err := threader.Thread(ctx, chat, "", name); err == nil && thread.Thread != "" {
			chat, started = merged(chat, thread), name
			if shared(chat) {
				g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
			}
		} else if err != nil {
			link.Log().Debug().Err(err).Msg("Could not create thread for handed-off session, continuing in home chat")
		}
	}
	// Per-person chats require an explicit sender unless a new thread was created.
	if personal(link.Config, chat) {
		return fmt.Errorf("The %s home chat uses per-person sessions, and a thread could not be created there for this session. Make a "+
			"direct chat the home chat by sending /sethome in it or with /settings %s, or turn off /settings %s.", link.Platform.Title,
			gatewayconfig.Home(link.Platform.Name), gatewayconfig.GroupPerUser)
	}
	from := Person{ID: chat.ID}
	key := g.key(link, chat, from)
	g.mu.Lock()
	r := g.routes[key]
	created := r == nil
	if created {
		r = &route{Key: key, Profile: link.Profile(), Platform: link.Platform.Name, Chat: chat, User: from, Updated: time.Now(),
			mu: memlock.New("route")}
		g.routes[key] = r
	}
	g.mu.Unlock()
	if started != "" {
		r.mu.Lock()
		r.Threaded, r.Titled = true, started
		r.mu.Unlock()
	}
	if g.held(session.GetId(), r) {
		return errors.New("Another chat is already linked to this session.")
	}
	r.mu.Lock()
	left := r.Session
	r.mu.Unlock()
	// Acquire session ownership locally before binding the route.
	id := session.GetId()
	agent, held := g.agent()
	if held {
		if err := agent.Hold(ctx, id); err != nil {
			if created {
				g.forget(ctx, store, link, r)
			}
			return err
		}
	}
	// Roll back route, reopen state, and local ownership if adoption fails.
	bound, reopened := false, false
	undo := func(failure error) error {
		quiet := context.WithoutCancel(ctx)
		switch {
		case bound && left != "":
			if err := g.bind(quiet, link, r, store, left); err != nil {
				link.Log().Warn().Str("session", left).Err(err).Msg("Could not restore previous route after failed handoff")
			}
		case created:
			g.forget(quiet, store, link, r)
		case bound:
			r.mu.Lock()
			r.Session = ""
			r.mu.Unlock()
			if err := g.save(quiet, link.Config, r); err != nil {
				link.Log().Warn().Err(err).Msg("Could not unbind route after failed handoff")
			}
		}
		if reopened {
			if err := store.End(quiet, id, session.GetEndReason()); err != nil {
				link.Log().Warn().Str("session", id).Err(err).Msg("Could not re-end session after failed handoff")
			}
		}
		if held && !session.GetOwner().GetHere() {
			if err := agent.Drop(quiet, id); err != nil {
				link.Log().Warn().Str("session", id).Err(err).Msg("Could not release session ownership after failed handoff")
			}
		}
		return failure
	}
	if session.GetEnded() != nil {
		if err := store.Reopen(ctx, id); err != nil {
			return undo(err)
		}
		reopened = true
	}
	// Mark subagent sessions as chat-owned before binding so peer lookup finds them.
	if err := chatOwned(ctx, store, session); err != nil {
		return undo(err)
	}
	// A protection that was off in the session does not come along into a chat that is not one person's, and it is back on before
	// the chat reaches the session (principal.go).
	r.mu.Lock()
	reader := r.User
	r.mu.Unlock()
	tightened, err := g.tighten(ctx, link, r, id, reader)
	if err != nil {
		return undo(err)
	}
	if err := g.bind(ctx, link, r, store, id); err != nil {
		bound = true
		return undo(err)
	}
	bound = true
	if err := g.stampPeer(ctx, link, r, store, id); err != nil {
		return undo(err)
	}
	if tightened != "" {
		g.tell(ctx, link, r, tightened)
	}
	if agent, ok := g.agent(); ok && left != "" && left != session.GetId() {
		if err := agent.Leave(ctx, left, session.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Warn().Str("session", left).Err(err).Msg("Previous chat session did not end cleanly")
		}
		used(ctx, link, store, id)
	}
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This chat continues "+titled(session)+", moved here from icebath."+g.recap(ctx, store, session.GetId()))
	return nil
}

// chatOwned marks subagent sessions with ChatAdoptedKey so peer-based lookup includes them.
func chatOwned(ctx context.Context, store sessions.Store, session *sessionsv1.Session) error {
	if session.GetRelation() != sessions.RelationSubagent && session.GetSource() != sessions.SourceSubagent {
		return nil
	}
	var settings map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) == nil && settings[sessions.ChatAdoptedKey] != nil {
		return nil
	}
	return store.Update(ctx, session.GetId(), sessions.Change{ModelConfig: map[string]any{sessions.ChatAdoptedKey: true}})
}

// stampPeer records the chat peer and transport profile on session and its compaction ancestors.
func (g *Gateway) stampPeer(ctx context.Context, link *Link, r *route, store sessions.Store, session string) error {
	r.mu.Lock()
	peer := g.peer(r)
	r.mu.Unlock()
	return store.Routing().StampPeer(ctx, session, link.Platform.Name, peer, sessions.PeerStamp{Profile: link.Profile(),
		TransportProfile: link.transport(), Ancestors: true, Messaging: true})
}
