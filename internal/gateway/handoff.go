package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hands a session over to a chat app of its profile, where it goes on in the app's home chat: the icebath that holds the profile's
// connection to the app takes it over within a few seconds. Only a session the person types into can go, never one that something nobody
// types into started, such as a schedule or the chat of a chat app. What the person is told, or why the session can't go there
func (g *Gateway) Handoff(ctx context.Context, cfg *config.Config, session, app string) (string, error) {
	store, err := g.store(cfg)
	if err != nil {
		return "", err
	}
	held, err := store.Get(ctx, session)
	if err != nil {
		return "", err
	}
	if g.unattended(cfg, held.GetSource()) {
		return "", errors.New("Only a session you type into on your computer can be handed over. Open icebath there and type /handoff with " +
			"the name of the chat app.")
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
			return "", errors.New("No chat app is set up for this profile. Set one up in /settings chat apps, then name it after /handoff.")
		}
		return "", fmt.Errorf("Name the chat app the session goes on in after /handoff: %s.", strs.Or(names))
	case !ok:
		return "", fmt.Errorf("There is no chat app named %s. Your chat apps are in /settings chat apps.", app)
	case !g.wanted(cfg, platform):
		return "", fmt.Errorf("%s is not connected for this profile. Set it up in /settings chat apps first.", platform.Title)
	}
	if _, err := g.address(cfg, platform, ""); err != nil {
		return "", fmt.Errorf("%s has no home chat for the session to go on in. Set Home chat in /settings chat apps first.", platform.Title)
	}
	if err := store.RequestHandoff(ctx, session, platform.Name); err != nil {
		return "", err
	}
	// Only where this icebath holds the connection is it known to be taken over at once; another icebath that holds it takes it over as
	// soon, and with none connected it waits for one
	if link, held := g.linked(cfg.Profile(), platform.Name); held {
		if _, err := link.connection(); err == nil {
			return "Handed over to " + platform.Title + ". The session goes on in your home chat there within a few seconds, and what you " +
				"write here from now on is not seen there.", nil
		}
	}
	return "Handed over to " + platform.Title + ". The session goes on in your home chat there as soon as an icebath connected to " +
		platform.Title + " takes it over: within a few seconds while one runs, else once one connects. What you write here after that is " +
		"not seen there.", nil
}

// Whether the sessions of the source are started by something nobody types into: a chat app of the profile, or a source of the runs,
// such as a schedule or a webhook
func (g *Gateway) unattended(cfg *config.Config, source string) bool {
	if _, chat := g.Platform(cfg, source); chat {
		return true
	}
	return g.runner != nil && slices.ContainsFunc(g.runner.Sources(), func(s runner.Source) bool { return strings.EqualFold(s.Name, source) })
}

// Makes the chat a session of the profile talks to the home chat of its app, where the results go of a delivery that names the app alone:
// what the chat is told
func (g *Gateway) SetHome(ctx context.Context, cfg *config.Config, session string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	platform := link.Platform
	address, named := strings.CutPrefix(target(platform, r.chat()), platform.Name+":")
	if !named || address == "" {
		return "", fmt.Errorf("%s has no way to name this chat for a delivery, so it can't be the home chat. Set Home chat in /settings "+
			"chat apps.", platform.Title)
	}
	if err := link.Config.Change(gatewayconfig.Home(platform.Name), address); err != nil {
		return "", fmt.Errorf("The home chat of %s was not changed. %s", platform.Title, strs.Full(err.Error()))
	}
	return "This chat is the home chat of " + platform.Title + " now: scheduled jobs and webhooks that deliver to " + platform.Title +
		" without naming a chat post here.", nil
}

// Takes over the sessions of the connection's profile handed to its app: each goes on in the app's home chat, which is told so with the
// last thing said. One an icebath claimed and ended before it took it over is taken over here, and one that can't be taken over is said
// why to the person in icebath
func (g *Gateway) handed(ctx context.Context, link *Link) {
	if _, err := link.connection(); err != nil {
		return
	}
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	// A session an icebath claimed and ended before it took it over waits again, once for each time the connection comes to stand: only
	// the icebath that holds the profile's connection to the app claims its sessions, and that is this one now
	since := link.standing()
	link.mu.Lock()
	fresh := !link.reclaimed.Equal(since)
	link.reclaimed = since
	link.mu.Unlock()
	if fresh {
		switch stranded, err := store.ReclaimHandoffs(ctx, link.Profile(), link.Platform.Name); {
		case err != nil:
			link.Log().Warn().Err(err).Msg("The sessions an icebath that ended was handing to a chat app could not be put back to waiting")
		case stranded > 0:
			link.Log().Info().Int("sessions", stranded).Msg("Sessions an icebath that ended was handing to a chat app are taken over here")
		}
	}
	// Those of the connection's profile alone are claimed, so one of another profile waits for that profile's connection untouched
	claimed, err := store.ClaimHandoffs(ctx, link.Profile(), link.Platform.Name)
	if err != nil {
		link.Log().Warn().Err(err).Msg("The sessions handed to a chat app could not be read")
		return
	}
	for _, id := range claimed {
		failure := ""
		session, err := store.Get(ctx, id)
		switch {
		case err != nil:
			failure = strs.Full(err.Error())
		default:
			if err := g.adopt(ctx, link, store, session); err != nil {
				failure = strs.Full(err.Error())
				g.sessions.TellIn(link.Profile(), "The session "+titled(session)+" could not be handed over to "+link.Platform.Title+". "+failure)
			}
		}
		if err := store.FinishHandoff(ctx, id, failure); err != nil {
			link.Log().Warn().Str("session", id).Err(err).Msg("A session handed to a chat app could not be marked as taken")
		}
	}
}

// Has the session handed to the connection's app go on in the app's home chat: in a thread started for it there where the app starts
// threads, so the home chat keeps the session it talks to, else in the home chat itself, which leaves the session it talked to
func (g *Gateway) adopt(ctx context.Context, link *Link, store sessions.Store, session *sessionsv1.Session) error {
	chat, err := g.address(link.Config, link.Platform, "")
	if err != nil {
		return err
	}
	conn, err := link.connection()
	if err != nil {
		return err
	}
	// What the app knows of the home chat says whether it is one person's, and a topic named by what it is called is found or made
	if describer, ok := conn.(Describer); ok {
		if known, err := describer.Describe(ctx, chat.ID); err == nil {
			// A home chat that is a thread, which an app such as Discord tells as the thread of its channel, stays the thread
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
		name := strs.Clip(strs.Line(titled(session)), threadTitle)
		if thread, err := threader.Thread(ctx, chat, "", name); err == nil && thread.Thread != "" {
			chat, started = merged(chat, thread), name
			if shared(chat) {
				g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
			}
		} else if err != nil {
			link.Log().Debug().Err(err).Msg("No thread could be started for a session handed over, so it goes on in the home chat")
		}
	}
	// A chat that keeps a session for each person has none to give a session nobody there wrote to
	if personal(link.Config, chat) {
		return fmt.Errorf("The home chat of %s keeps a session for each person, and no thread could be started there for this one. Make a "+
			"direct chat the home chat in /settings chat apps, or turn off Session per person there.", link.Platform.Title)
	}
	from := Person{ID: chat.ID}
	key := g.key(link, chat, from)
	g.mu.Lock()
	r := g.routes[key]
	if r == nil {
		r = &route{Key: key, Profile: link.Profile(), Platform: link.Platform.Name, Chat: chat, User: from, Updated: time.Now()}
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
	if session.GetEnded() != nil {
		if err := store.Reopen(ctx, session.GetId()); err != nil {
			return err
		}
	}
	if err := g.bind(ctx, link, r, store, session.GetId()); err != nil {
		return err
	}
	platform := link.Platform.Name
	if err := store.Update(ctx, session.GetId(), sessions.Change{Source: &platform, Peer: g.peer(r)}); err != nil {
		return err
	}
	if agent, ok := g.agent(); ok && left != "" && left != session.GetId() {
		if err := agent.Leave(ctx, left, session.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Warn().Str("session", left).Err(err).Msg("The session a chat left did not end cleanly")
		}
	}
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This chat goes on in "+titled(session)+", handed over from icebath."+g.recap(ctx, store, session.GetId()))
	return nil
}
