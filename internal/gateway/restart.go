package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// restartedNotice is posted to each chat that asked for a restart once icebath is back.
	restartedNotice = "♻️ icebath restarted. Your session continues."
	// restartNoticeLife is how long an undelivered restart notice is kept: long enough for a slow drain and a chat app's reconnects,
	// short enough that a chat whose app never comes back is not answered hours later.
	restartNoticeLife = 30 * time.Minute
	// updateNoticeLife is how long the notice owed to a chat that asked for an update is kept: an update restart can take longer, and
	// the chat app may reconnect late after it.
	updateNoticeLife = time.Hour
	// restartAckWait bounds delivering the /restart acknowledgement before the stop begins.
	restartAckWait = 10 * time.Second
	// restartNoticeWait bounds one delivery of a restart notice.
	restartNoticeWait = 15 * time.Second
	// restartFileName holds the chats owed the restart notice, in the gateway folder of the settings folder.
	restartFileName = "restart_notify.json"
)

// lifecycle holds the gateway's state around restarts, stops and idle sleep (restart.go, homes.go, loops.go, sleep.go).
type lifecycle struct {
	mu sync.Mutex
	// notices serializes reading and writing the restart notice file, so the boot pass and a replay never send a notice twice.
	notices sync.Mutex
	// claimed holds the IDs of the askers the boot pass read: a replay answers only these, as newer ones belong to a later restart.
	claimed map[string]bool
	// asking holds the chats that asked for the restart this process stops for, by homeKey.
	asking map[string]bool
	// resumeOnce decides once per boot whether interrupted replies may resume (loops.go Resuming), and resumes holds the answer.
	resumeOnce sync.Once
	resumes    bool
	// muted is set when the restart loop guard quieted this stop's home chat notice, so the next boot owes no online notice.
	muted bool
	// owed holds the profiles whose home chats were told at this stop that icebath is stopping, owed the online notice (homes.go).
	owed map[string]bool
	// sleep holds the idle sleep hand-overs and state (sleep.go).
	sleep sleepState
	// sessionsOnly is set when this server process serves sessions only, connecting no chat apps and firing no schedules (sessions.go).
	sessionsOnly bool
	// winding is set once the process began to stop (Halting), after which nothing new is injected into a chat's session (errand.go).
	winding bool
	// served is set once the chat apps service started in this process (Start), and stays set after it stops, and server when this
	// process is the server of its settings folder (Serves). Either makes its stop one the notice loop chain counts (homes.go hosting).
	served, server bool
}

// restartAsker is a chat owed the notice that icebath is back after the restart it asked for.
type restartAsker struct {
	ID      string    `json:"id"`
	Profile string    `json:"profile"`
	App     string    `json:"app"`
	Chat    Chat      `json:"chat"`
	At      time.Time `json:"at"`
	// Notice replaces restartedNotice, such as the version an update restarted icebath on, and keeps the notice for updateNoticeLife.
	Notice string `json:"notice,omitempty"`
}

// told returns the notice the asker is owed and how long it is kept undelivered.
func (a restartAsker) told() (string, time.Duration) {
	if a.Notice != "" {
		return a.Notice, updateNoticeLife
	}
	return restartedNotice, restartNoticeLife
}

// restartNotices is the restart notice file.
type restartNotices struct {
	Askers []restartAsker `json:"askers"`
}

// Poller is implemented by connections that fetch their input by polling the chat app. A restart cutover has them stop fetching and
// confirm what they fetched before the server stops, so nothing fetched is lost or fetched again by the next server.
type Poller interface {
	// SettleInput stops fetching new input and confirms what was fetched, returning once the chat app knows.
	SettleInput(ctx context.Context) error
	// ResumeInput starts fetching again after a restart that did not go ahead.
	ResumeInput(ctx context.Context) error
}

// homeKey identifies a chat, with its thread, reached through a profile's chat app.
func homeKey(profile, app string, chat Chat) string {
	return profile + "\x00" + app + "\x00" + chat.ID + "\x00" + chat.Thread
}

// RestartWith runs /restart with its argument from session in cfg's profile: no argument restarts once the work in progress finishes,
// "now" restarts at once and stops that work, and "cancel" cancels a restart that is still waiting.
func (g *Gateway) RestartWith(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	g.controls.mu.Lock()
	restart := g.controls.restart
	g.controls.mu.Unlock()
	if restart == nil {
		return "", errors.New("This icebath server cannot restart itself because no service manager runs it. Restart it on the " +
			"computer where it was started.")
	}
	ask := RestartAsk{Profile: cfg.Profile(), By: strings.TrimSpace(slash.By(ctx)), Planned: func() {}}
	switch strings.ToLower(strings.TrimSpace(argument)) {
	case "":
	case "now":
		ask.Now = true
	case "cancel":
		ask.Cancel = true
	default:
		return "", fmt.Errorf("/restart does not take %q. Send /restart to restart once the work in progress finishes, /restart now "+
			"to restart at once, or /restart cancel to cancel a waiting restart.", argument)
	}
	if g.runner != nil {
		ask.Planned = g.runner.Restarting
	}
	g.restartAsk(&ask, cfg.Profile(), session)
	return restart(ctx, ask)
}

// restartAsk fills in what a restart needs from where /restart came from: the asking chat, an acknowledgement sent before the stop
// begins, a later notice of failure, and the record that has the chat told once icebath is back.
func (g *Gateway) restartAsk(ask *RestartAsk, profile, session string) {
	link, r, ok := g.chatting(profile, session)
	if !ok {
		if g.runner != nil && session != "" {
			ask.Tell = func(text string) {
				if err := g.runner.Note(context.WithoutCancel(g.ctx), session, text); err != nil {
					log.Debug().Str("session", session).Err(err).Msg("Could not tell the session about the restart")
				}
			}
		}
		return
	}
	r.mu.Lock()
	chat, user, asked := r.Chat, r.User, r.Asked
	if len(r.Taken) > 0 {
		asked = r.Taken[len(r.Taken)-1]
	}
	r.mu.Unlock()
	ask.App, ask.Chat = link.Platform.Name, chat
	ask.Ack = func(ctx context.Context, text string) bool {
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartAckWait)
		defer cancel()
		sent, made, err := g.posts(g.inLanguage(bounded, link, r, user), link, chat, text, sending{reply: asked})
		if err == nil {
			return true
		}
		// A request that may have reached the chat app counts as delivered, so the reply path does not post a second copy.
		landed := len(sent.IDs) > 0 || made.landed() || (made.tried && !neverLeft(err) && timedOut(err))
		if !landed {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not send the /restart acknowledgement before the stop; it goes " +
				"out as the reply")
		}
		return landed
	}
	ask.Tell = func(text string) { g.tell(link.ctx, link, r, text) }
	asker := restartAsker{ID: strs.Random(12), Profile: link.Profile(), App: link.Platform.Name, Chat: chat}
	planned := ask.Planned
	ask.Planned = func() {
		g.restartAsked(asker)
		if planned != nil {
			planned()
		}
	}
	ask.Unplanned = func() { g.restartUnasked(asker) }
}

// timedOut reports whether err is a timeout, which leaves open whether the request reached the chat app.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}

// restartFile returns the path of the restart notice file.
func (g *Gateway) restartFile() string {
	return filepath.Join(g.config.Dir(), "gateway", restartFileName)
}

// readRestarts reads the restart notice file; a missing or unreadable file holds no askers.
func (g *Gateway) readRestarts() restartNotices {
	var notices restartNotices
	data, err := os.ReadFile(g.restartFile())
	if err != nil {
		return notices
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\ufeff")), &notices); err != nil {
		log.Warn().Err(err).Str("file", g.restartFile()).Msg("The restart notice file could not be read, so no chat is told icebath " +
			"is back")
		return restartNotices{}
	}
	return notices
}

// writeRestarts writes the restart notice file, or removes it once no asker is left.
func (g *Gateway) writeRestarts(notices restartNotices) {
	path := g.restartFile()
	if len(notices.Askers) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Debug().Err(err).Str("file", path).Msg("Could not remove the restart notice file")
		}
		return
	}
	data, err := json.Marshal(notices)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Str("file", path).Msg("Could not record the chat to tell once icebath is back after the restart")
	}
}

// restartAsked records the chat that asked for the restart this process stops for: it is told once icebath is back, and hears the
// stop notice even where warning notices are hidden. An unwritable file costs the notice, never the restart.
func (g *Gateway) restartAsked(asker restartAsker) {
	asker.At = time.Now()
	g.lifecycle.mu.Lock()
	if g.lifecycle.asking == nil {
		g.lifecycle.asking = map[string]bool{}
	}
	g.lifecycle.asking[homeKey(asker.Profile, asker.App, asker.Chat)] = true
	g.lifecycle.mu.Unlock()
	g.lifecycle.notices.Lock()
	defer g.lifecycle.notices.Unlock()
	notices := g.readRestarts()
	notices.Askers = append(notices.Askers, asker)
	g.writeRestarts(notices)
}

// restartUnasked drops what restartAsked recorded, for a restart the service manager refused.
func (g *Gateway) restartUnasked(asker restartAsker) {
	g.lifecycle.mu.Lock()
	delete(g.lifecycle.asking, homeKey(asker.Profile, asker.App, asker.Chat))
	g.lifecycle.mu.Unlock()
	g.lifecycle.notices.Lock()
	defer g.lifecycle.notices.Unlock()
	notices := g.readRestarts()
	notices.Askers = slices.DeleteFunc(notices.Askers, func(a restartAsker) bool { return a.ID == asker.ID })
	g.writeRestarts(notices)
}

// restartAsking reports whether chat on link asked for the restart this process stops for.
func (g *Gateway) restartAsking(link *Link, chat Chat) bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.asking[homeKey(link.Profile(), link.Platform.Name, chat)]
}

// hushed reports whether the stop notice skips chat on link: the app's restart notices are off, or it hides warning notices. The chat
// that asked for the restart always hears it, because the restart is what it asked for.
func (g *Gateway) hushed(link *Link, chat Chat) bool {
	if g.restartAsking(link, chat) {
		return false
	}
	if !link.Config.GetBool(gatewayconfig.RestartNotice(link.Platform.Name)) {
		link.Log().Info().Str("chat", chat.ID).Msg("The stop notice was not sent because restart notices are off for this chat app")
		return true
	}
	return link.shows(gatewayconfig.LeafQuietWarnings, false)
}

// restartBoot is the boot pass of the restart notice: it claims the askers the file holds and tells each chat icebath is back. A chat
// whose app is not connected yet keeps its notice for restartReplay.
func (g *Gateway) restartBoot(ctx context.Context) {
	g.lifecycle.notices.Lock()
	defer g.lifecycle.notices.Unlock()
	notices := g.readRestarts()
	claimed := map[string]bool{}
	for _, asker := range notices.Askers {
		claimed[asker.ID] = true
	}
	g.lifecycle.mu.Lock()
	g.lifecycle.claimed = claimed
	g.lifecycle.mu.Unlock()
	if len(claimed) > 0 {
		g.restartDeliver(ctx, notices, claimed)
	}
}

// restartReplay retries the claimed restart notices in the background, after a chat app connects. It does nothing while this process
// stops for a restart, when the file belongs to the next boot.
func (g *Gateway) restartReplay() {
	if g.runner != nil && g.runner.Restarts() {
		return
	}
	g.lifecycle.mu.Lock()
	claimed := maps.Clone(g.lifecycle.claimed)
	g.lifecycle.mu.Unlock()
	if len(claimed) == 0 {
		return
	}
	g.background(func() {
		g.lifecycle.notices.Lock()
		defer g.lifecycle.notices.Unlock()
		g.restartDeliver(g.ctx, g.readRestarts(), claimed)
	})
}

// restartDeliver tells each claimed asker in notices that icebath is back and writes back the askers still owed a notice. A notice is
// kept while its chat app is not connected or refused the send before it left, and dropped once delivered, refused for good, turned off
// for the app or older than restartNoticeLife. The caller holds lifecycle.notices.
func (g *Gateway) restartDeliver(ctx context.Context, notices restartNotices, claimed map[string]bool) {
	var kept []restartAsker
	for _, asker := range notices.Askers {
		if claimed[asker.ID] && g.restartTold(ctx, asker) {
			g.lifecycle.mu.Lock()
			delete(g.lifecycle.claimed, asker.ID)
			g.lifecycle.mu.Unlock()
			continue
		}
		kept = append(kept, asker)
	}
	g.writeRestarts(restartNotices{Askers: kept})
}

// restartTold makes one attempt at the restart notice for asker and reports whether the asker is settled (delivered, refused for good,
// turned off or expired), false when the notice stays owed.
func (g *Gateway) restartTold(ctx context.Context, asker restartAsker) bool {
	notice, life := asker.told()
	if time.Since(asker.At) > life {
		log.Warn().Str("app", asker.App).Str("chat", asker.Chat.ID).Msg("The restart notice was dropped because it stayed undelivered " +
			"for " + strs.Rounded(life))
		return true
	}
	link, ok := g.linked(asker.Profile, asker.App)
	if !ok {
		log.Info().Str("app", asker.App).Str("chat", asker.Chat.ID).Msg("The restart notice waits for its chat app to connect")
		return false
	}
	if !link.Config.GetBool(gatewayconfig.RestartNotice(asker.App)) {
		link.Log().Info().Str("chat", asker.Chat.ID).Msg("The restart notice was not sent because restart notices are off for this chat app")
		return true
	}
	if _, err := link.connection(); err != nil {
		link.Log().Info().Str("chat", asker.Chat.ID).Msg("The restart notice waits for its chat app to reconnect")
		return false
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartNoticeWait)
	defer cancel()
	if _, _, err := g.posts(bounded, link, asker.Chat, notice, sending{role: Interim}); err != nil {
		if neverLeft(err) {
			link.Log().Warn().Str("chat", asker.Chat.ID).Err(err).Msg("The restart notice was not delivered; it is sent again once the " +
				"chat app is reachable")
			return false
		}
		link.Log().Warn().Str("chat", asker.Chat.ID).Err(err).Msg("The restart notice was not delivered")
		return true
	}
	link.Log().Info().Str("chat", asker.Chat.ID).Msg("Told the chat that asked for the restart that icebath is back")
	return true
}

// Cutover has every connected chat app that polls for its input stop fetching and confirm what it fetched, for a restart. resume
// starts the fetching again when the restart does not go ahead. ok is false when an app could not settle, and the apps already settled
// are resumed.
func (g *Gateway) Cutover(ctx context.Context) (resume func(), ok bool) {
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	var settled []Poller
	resume = func() {
		for _, poller := range settled {
			if err := poller.ResumeInput(context.WithoutCancel(ctx)); err != nil {
				log.Warn().Err(err).Msg("A chat app did not resume fetching input after a restart that did not go ahead")
			}
		}
	}
	for _, link := range links {
		conn, err := link.connection()
		if err != nil {
			continue
		}
		poller, polls := conn.(Poller)
		if !polls {
			continue
		}
		if err := poller.SettleInput(ctx); err != nil {
			link.Log().Warn().Err(err).Msg("The chat app could not settle its input for the restart")
			resume()
			return nil, false
		}
		settled = append(settled, poller)
	}
	return resume, true
}
