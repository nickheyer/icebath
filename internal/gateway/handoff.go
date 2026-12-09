package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Moves a session to a chat app in its profile, where it continues in the app home chat: the icebath with the profile connection to the
// app takes the session over within a few seconds. Only a session the user is typing into on this computer can move, never a session
// owned by a chat app or by an unattended source such as a schedule. Returns the message for the user, or the reason the session can't
// move there
func (g *Gateway) Handoff(ctx context.Context, cfg *config.Config, session, app string) (string, error) {
	store, err := g.store(cfg)
	if err != nil {
		return "", err
	}
	held, err := store.Get(ctx, session)
	if err != nil {
		return "", err
	}
	if g.unattended(cfg, sessions.Surface(held)) {
		return "", errors.New("Only a local terminal session can be moved to a chat app. Open icebath on your computer and type /handoff " +
			"followed by the chat app's name.")
	}
	platform, ok := g.Platform(cfg, app)
	switch {
	case strings.TrimSpace(app) == "":
		var names []string
		for _, each := range g.Platforms(cfg) {
			if Wanted(cfg, each) {
				names = append(names, each.Name)
			}
		}
		if len(names) == 0 {
			return "", errors.New("No chat app is set up for this profile. Set one up in /settings chat apps, then run /handoff <app>.")
		}
		return "", fmt.Errorf("Add a chat app after /handoff: %s.", strs.Or(names))
	case !ok:
		return "", fmt.Errorf("There is no chat app named %s. Your chat apps are in /settings chat apps.", app)
	case !Wanted(cfg, platform):
		return "", fmt.Errorf("%s is not connected for this profile. Set it up in /settings chat apps first.", platform.Title)
	}
	if _, err := g.address(cfg, platform, ""); err != nil {
		return "", fmt.Errorf("%s has no home chat for the session. Set Home chat in /settings chat apps first.", platform.Title)
	}
	if err := g.requested(ctx, cfg, store, session, platform); err != nil {
		return "", err
	}
	// Only when this icebath holds the connection is the takeover known to be immediate. Another icebath with the connection takes it over
	// just as soon, and when no icebath is connected the session waits
	if link, held := g.linked(cfg.Profile(), platform.Name); held {
		if _, err := link.connection(); err == nil {
			return "Moved to " + platform.Title + ". The session continues in your home chat there within a few seconds. Messages you " +
				"write here are no longer sent there.", nil
		}
	}
	// The icebath connected to the app runs the session afterward, and it can take the session only after this icebath releases it
	if agent, ok := g.agent(); ok {
		if err := agent.Release(ctx, session); err != nil {
			return "", err
		}
	}
	return "Moved to " + platform.Title + ". The session continues in your home chat there once an icebath connected to " +
		platform.Title + " picks it up: within a few seconds if one is running, or when one connects. After that, messages you write here " +
		"are not sent there.", nil
}

// Whether sessions from the source start without anyone typing: a chat app in the profile, or a run source, for example a schedule or
// a webhook
func (g *Gateway) unattended(cfg *config.Config, source string) bool {
	if _, chat := g.Platform(cfg, source); chat {
		return true
	}
	return g.runner != nil && slices.ContainsFunc(g.runner.Sources(), func(s runner.Source) bool { return strings.EqualFold(s.Name, source) })
}

// The reasons a session can't move to a chat app while the store finds work that owns it, which the user resolves before asking again
const (
	handoffBusy = "The session is still busy with a reply, a summary or a background task, so it was not moved. Run /handoff again " +
		"once that work is done."
	handoffCutOff = "A reply in this session was cut off when icebath stopped, so the session was not moved. Send /continue to pick the " +
		"reply up or /discard to drop it, then run /handoff again."
)

// Asks the store for the move of the session to the app, which the icebath connected to the app claims. The store refuses the move while
// work still runs in the session or a reply of it was cut off when icebath stopped, and a session moves once at a time: a move to the app
// that waits already stays as it is, and a move to another app that no icebath claimed yet fails with the reason that this one replaced
// it, the way a move fails when the one waiting for it gives up. A move that an icebath claimed is not touched, and the user waits for it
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
			// A claim that came first keeps the move, which the next request then finds running
			replaced := "A move to " + platform.Title + " was asked for in its place."
			if _, err := coordination.FailHandoff(ctx, session, replaced, []authority.HandoffStatus{authority.HandoffPending}); err != nil {
				return err
			}
		case state.State == authority.HandoffRunning:
			title := state.Platform
			if moving, ok := g.Platform(cfg, state.Platform); ok {
				title = moving.Title
			}
			return fmt.Errorf("This session is moving to %s right now. Wait until it continues there, then run /handoff again if you "+
				"want it somewhere else.", title)
		case state.State.Requestable():
			// The move settled since the request, so it is asked for once more
		}
	}
	return errors.New("The session's move to a chat app changed while this one was asked for, so it was not moved. Run /handoff again.")
}

// handoffRefusal returns the reason the store refused a move for the user: the work that still owns the session, which they finish or
// resolve first. Any other error is returned as it is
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

// Sets the home chat for an app to the chat a session in the profile talks to. Deliveries that name only the app go there. Returns the
// message for the chat
func (g *Gateway) SetHome(ctx context.Context, cfg *config.Config, session string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	platform := link.Platform
	address, named := strings.CutPrefix(target(platform, r.chat()), platform.Name+":")
	if !named || address == "" {
		return "", fmt.Errorf("%s can't address this chat for deliveries, so it can't be the home chat. Set Home chat in /settings "+
			"chat apps.", platform.Title)
	}
	if err := link.Config.Change(gatewayconfig.Home(platform.Name), address); err != nil {
		return "", fmt.Errorf("The %s home chat was not changed. %s", platform.Title, strs.Full(err.Error()))
	}
	return "This chat is now the " + platform.Title + " home chat: scheduled jobs and webhooks that deliver to " + platform.Title +
		" without naming a chat post here.", nil
}

// Takes over the sessions from the connection profile that were moved to its app. Each continues in the app home chat, which gets a
// notice with the last message. The moves that an icebath which stopped had claimed are settled first, and when a session can't be taken
// over, icebath tells the user why
func (g *Gateway) handed(ctx context.Context, link *Link) {
	if _, err := link.connection(); err != nil {
		return
	}
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	coordination := store.Coordination()
	// Only the icebath with the profile connection to the app claims its sessions, and that is this icebath now, so the moves that an
	// icebath which stopped had claimed are settled here, once each time the connection comes up
	since := link.standing()
	link.mu.Lock()
	fresh := !link.reclaimed.Equal(since)
	link.reclaimed = since
	link.mu.Unlock()
	if fresh {
		g.stranded(ctx, link, store)
	}
	// Only sessions from the connection profile are claimed, so a session from another profile stays untouched and waits for its own
	// profile connection. Nothing is written while no session of the profile waits to move to the app
	waiting := coordination.PendingHandoffs(ctx, link.Profile())
	if !slices.ContainsFunc(waiting, func(pending authority.PendingHandoff) bool { return pending.Platform == link.Platform.Name }) {
		return
	}
	claimed, err := coordination.ClaimHandoffs(ctx, link.Profile(), link.Platform.Name)
	switch {
	case errors.Is(err, sessions.ErrNoProcess):
		link.Log().Debug().Msg("Sessions waiting to move to a chat app are left to an icebath that has a process key")
		return
	case err != nil:
		link.Log().Warn().Err(err).Msg("Sessions waiting to move to a chat app could not be claimed")
		return
	}
	for _, id := range claimed {
		g.takeOver(ctx, link, store, id)
	}
}

// Settles the moves to the connection's app that an icebath which stopped had claimed and not finished. A move whose session no chat
// has yet waits to be claimed again, as nothing reached a chat and the move can still complete. A move whose session a chat may have
// already fails, and the user is told to look for the session in the home chat, as the icebath that stopped may have moved it there in
// part
func (g *Gateway) stranded(ctx context.Context, link *Link, store sessions.Store) {
	failure := "The icebath moving it to " + link.Platform.Title + " stopped partway. Look for the session in the home chat there, and if " +
		"it is not there, run /handoff " + link.Platform.Name + " in it again."
	reclaim := store.Coordination().ReclaimHandoffs(ctx, link.Profile(), link.Platform.Name, failure)
	if len(reclaim.Requeued) > 0 {
		link.Log().Info().Int("sessions", len(reclaim.Requeued)).Msg("Sessions that a stopped icebath was moving to a chat app are picked up here")
	}
	for _, id := range reclaim.Failed {
		name := "Session " + id
		if session, err := store.Get(ctx, id); err == nil {
			name = titled(session)
		}
		link.Log().Warn().Str("session", id).Msg("A session that a stopped icebath was moving to a chat app may have reached the chat in part")
		g.sessions.TellIn(link.Profile(), "The session "+name+" could not be moved to "+link.Platform.Title+". "+failure)
	}
}

// Carries out the move of a session that this icebath claimed for the connection's app, and stores how it ended: completed once the
// home chat continues the session, and failed otherwise, with the reason the user is told. The store checks again that no work owns the
// session before this icebath takes it, so a turn that started after the move was asked for still wins. A move that can still go ahead
// waits to be claimed again for up to handoffWait (handoffWaits), and then fails while this icebath still claims it. A move that icebath
// stopping cut short was undone, and waits for the next icebath connected to the app
func (g *Gateway) takeOver(ctx context.Context, link *Link, store sessions.Store, id string) {
	coordination := store.Coordination()
	session, err := store.Get(ctx, id)
	if errors.Is(err, sessions.ErrNotFound) {
		// The session was deleted after the claim, and its move went with it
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
			link.Log().Warn().Str("session", id).Err(err).Msg("A session moving to a chat app could not wait to be claimed again")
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
	g.sessions.TellIn(link.Profile(), "The session "+name+" could not be moved to "+link.Platform.Title+". "+failure)
	// A move that waited its longest fails only while this icebath still claims it
	var only []authority.HandoffStatus
	if waits {
		only = []authority.HandoffStatus{authority.HandoffRunning}
	}
	g.endHandoff(ctx, link, id, failure, only)
}

// handoffWaits reports whether a move that failed with err can still go ahead when it is claimed again: the icebath that moved the
// session still releases it, which it does once the note of its command is delivered and a reply it stops ended, work still runs in the
// session, or the store was busy or out of reach for a moment
func handoffWaits(err error) bool {
	if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
		return true
	}
	if unsettled, ok := errors.AsType[*fault.HandoffUnsettled](err); ok {
		return unsettled.Reason == fault.ReasonSessionBusy
	}
	return errors.Is(err, fault.ErrTransient)
}

// How long the end of a move that the store did not take waits before it is written again
const handoffRetry = 5 * time.Second

// endHandoff stores how the move of a session that this icebath claimed ended: completed for an empty failure, and otherwise failed with
// the failure, only from one of the states in only when it names any. The end is written also while icebath stops, and an end the store
// did not take is written again every handoffRetry until it is taken or icebath stops, so a move this icebath ended never stays claimed
// by a process that runs, where the next request of the session would find it in flight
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
	link.Log().Warn().Str("session", id).Err(err).Msg("How a session's move to a chat app ended could not be stored, so it is stored again shortly")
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

// Longest wait for a session moved to the app until the icebath that moved it releases it, or until the work that still runs in it ends
const handoffWait = time.Minute

// Takes out the route a hand-over made for the chat and could not use, from those the gateway keeps and from the store
func (g *Gateway) forget(ctx context.Context, store sessions.Store, link *Link, r *route) {
	g.mu.Lock()
	if g.routes[r.Key] == r {
		delete(g.routes, r.Key)
	}
	g.mu.Unlock()
	if err := store.DeleteRoute(context.WithoutCancel(ctx), r.Platform, r.Key); err != nil {
		link.Log().Warn().Err(err).Msg("A chat's route could not be taken out after a failed hand-over")
	}
}

// Whether the session moved to the app may keep waiting for the icebath that moved it, because it has waited less than handoffWait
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

// Forgets the wait for a session moved to the app, after the takeover succeeded or failed
func (link *Link) handedOver(session string) {
	link.mu.Lock()
	defer link.mu.Unlock()
	delete(link.awaited, session)
}

// adopt makes the session transferred to the connection's app continue in the app's home chat: in a new thread there when the app starts
// threads, so the home chat keeps its current session, otherwise in the home chat itself, which leaves its previous session.
func (g *Gateway) adopt(ctx context.Context, link *Link, store sessions.Store, session *sessionsv1.Session) error {
	chat, err := g.address(link.Config, link.Platform, "")
	if err != nil {
		return err
	}
	conn, err := link.connection()
	if err != nil {
		return err
	}
	// The app details for the home chat tell whether it belongs to one user, and a topic with the right title is found or created
	if describer, ok := conn.(Describer); ok {
		if known, err := describer.Describe(ctx, chat.ID); err == nil {
			// A home chat that is a thread, for example a Discord channel thread, stays that thread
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
			link.Log().Debug().Err(err).Msg("No thread could be started for a moved session, so it continues in the home chat")
		}
	}
	// A chat that keeps a session for each user can only host a session started by someone who wrote there
	if personal(link.Config, chat) {
		return fmt.Errorf("The %s home chat keeps a session for each user, and no thread could be started there for this session. Make a "+
			"direct chat the home chat in /settings chat apps, or turn off Session per person there.", link.Platform.Title)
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
		return errors.New("Another chat talks to the session already.")
	}
	r.mu.Lock()
	left := r.Session
	r.mu.Unlock()
	// The session continues in this icebath, which takes it before a chat is bound to it. A session another icebath still runs stays there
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
	// A move that fails from here restores the session to its previous state: the chat talks to its previous session, the session is
	// ended again if it was ended before, and this icebath releases it unless it ran the session before
	bound, reopened := false, false
	undo := func(failure error) error {
		quiet := context.WithoutCancel(ctx)
		switch {
		case bound && left != "":
			if err := g.bind(quiet, link, r, store, left); err != nil {
				link.Log().Warn().Str("session", left).Err(err).Msg("A chat could not go back to its session after a failed hand-over")
			}
		case created:
			g.forget(quiet, store, link, r)
		case bound:
			r.mu.Lock()
			r.Session = ""
			r.mu.Unlock()
			if err := g.save(quiet, link.Config, r); err != nil {
				link.Log().Warn().Err(err).Msg("A chat could not release a session after a failed handoff")
			}
		}
		if reopened {
			if err := store.End(quiet, id, session.GetEndReason()); err != nil {
				link.Log().Warn().Str("session", id).Err(err).Msg("A session could not be ended again after a failed hand-over")
			}
		}
		if held && !session.GetOwner().GetHere() {
			if err := agent.Drop(quiet, id); err != nil {
				link.Log().Warn().Str("session", id).Err(err).Msg("A session could not be released after a failed handoff")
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
	// A session an agent started for a task becomes the chat's own before the chat takes it
	if err := chatOwned(ctx, store, session); err != nil {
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
	if agent, ok := g.agent(); ok && left != "" && left != session.GetId() {
		if err := agent.Leave(ctx, left, session.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Warn().Str("session", left).Err(err).Msg("A chat's previous session did not end cleanly")
		}
		used(ctx, link, store, id)
	}
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This chat continues "+titled(session)+", moved here from icebath."+g.recap(ctx, store, session.GetId()))
	return nil
}

// chatOwned marks a session that an agent started for a task as one a person moved a chat onto (sessions.ChatAdoptedKey). Finding the
// chat's session by its peer takes such a session from then on, where it leaves out every other session an agent started. The mark goes
// on before the chat is bound to the session, so a mark that fails leaves the chat as it was. Any other session, and one that carries the
// mark already, is left as it is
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

// stampPeer stamps the chat app and the chat peer of the route on the session a chat was moved onto, and on every compression ancestor of
// it, with the profile that holds the app account as the transport profile, so the chat finds the session again by itself. A local
// conversation whose current session the stamp reaches goes to the chat app in the same write: its earlier sessions take the chat's
// identity, its title follows to the session the chat continues, and its receipt is released, so the conversation opens from the chat from
// then on
func (g *Gateway) stampPeer(ctx context.Context, link *Link, r *route, store sessions.Store, session string) error {
	r.mu.Lock()
	peer := g.peer(r)
	r.mu.Unlock()
	return store.Routing().StampPeer(ctx, session, link.Platform.Name, peer, sessions.PeerStamp{Profile: link.Profile(),
		TransportProfile: link.transport(), Ancestors: true, Messaging: true})
}
