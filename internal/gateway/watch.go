package gateway

import (
	"context"
	"fmt"
	"sync"
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// A chat is told when its running reply has stopped moving, before the agent's liveness limit stops that reply, and a person whose
// message waits behind it is told so in those words: without the notice nothing tells them why no answer comes. The watch is a timer
// armed when a reply begins and ended when the reply ends. When it fires it asks the agent how long the reply has made no progress, which is the one clock for that: the
// gateway keeps none of its own, since a long tool call sends the chat nothing and is still work. Nothing here stops the reply; the
// agent's own liveness limit does that later.

// Lively is implemented by agents that can tell how long a session's running reply has made no progress.
type Lively interface {
	// Stalled returns how long the reply running in session has made no progress while it ran no model request or tool call and
	// waited on nobody, what it last did, and whether a reply is running there at all.
	Stalled(ctx context.Context, session string) (idle time.Duration, last string, running bool)
}

// stallNotice tells a chat that the reply its message waits behind has stopped making progress.
const stallNotice = "⚠️ The reply ahead of your message has made no progress for %s. Send /stop to cancel it, or /new to start a " +
	"new session."

// stallAlone tells a chat nobody wrote in since that its running reply has stopped making progress.
const stallAlone = "⚠️ The reply has made no progress for %s. If it stays that way icebath stops it. Send /stop to cancel it now."

const (
	// stallAgain is how long after a notice that could not be posted the reply is looked at again.
	stallAgain = 30 * time.Second
	// stallLeast is the shortest wait before a reply that was moving a moment ago is looked at again.
	stallLeast = time.Second
)

// stallWatch watches one followed session for a running reply that stopped making progress.
type stallWatch struct {
	mu    sync.Mutex
	timer *time.Timer
	// gen counts arms and disarms, so a timer that fires after the watch moved on does nothing.
	gen uint64
	// told is set once the chat heard about the current stall, so it hears once until the reply moves again.
	told bool
	// waits is set once a message was taken behind the reply, which the notice then says.
	waits bool
}

// stallArm starts watching f's running reply: when it begins, and again, with waits set, when a message was just taken behind it. A
// watch already running stays as it is and learns that a message waits.
func (g *Gateway) stallArm(ctx context.Context, f *follow, waits bool) {
	limit := f.link.Config.GetDuration(gatewayconfig.StallNotice)
	agent, ok := g.agent()
	if _, lively := agent.(Lively); !ok || !lively || limit <= 0 || !f.replying {
		return
	}
	w := &f.stall
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waits = w.waits || waits
	if w.timer != nil {
		return
	}
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(limit, func() { g.stallChecked(ctx, f, gen) })
}

// stallChecked runs stallCheck from the watch's timer, which has a goroutine of its own (crash.go).
func (g *Gateway) stallChecked(ctx context.Context, f *follow, gen uint64) {
	defer g.sparedOn(f.link, f.route, "watching a reply for a stall")
	g.stallCheck(ctx, f, gen)
}

// stallDisarm ends the watch on f: the reply ended, a new one began, or the session is no longer followed.
func (g *Gateway) stallDisarm(f *follow) {
	w := &f.stall
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.gen, w.told, w.waits = w.gen+1, false, false
}

// stallCheck runs when the watch's timer fires. It tells the chat once when the reply has made no progress for the stall notice
// time, forgets that it did once the reply moves again, and sets the timer for the next moment worth looking at.
func (g *Gateway) stallCheck(ctx context.Context, f *follow, gen uint64) {
	w := &f.stall
	again := func(wait time.Duration) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.gen != gen || ctx.Err() != nil {
			return
		}
		w.timer = time.AfterFunc(max(wait, stallLeast), func() { g.stallChecked(ctx, f, gen) })
	}
	w.mu.Lock()
	current, told, waits := w.gen == gen, w.told, w.waits
	w.mu.Unlock()
	if !current || ctx.Err() != nil {
		return
	}
	link, r := f.link, f.route
	limit := link.Config.GetDuration(gatewayconfig.StallNotice)
	agent, ok := g.agent()
	lively, able := agent.(Lively)
	r.mu.Lock()
	session, busy, latest := r.Session, r.busy, r.User
	r.mu.Unlock()
	if !ok || !able || limit <= 0 || !busy {
		g.stallDisarm(f)
		return
	}
	idle, last, running := lively.Stalled(ctx, session)
	if !running {
		g.stallDisarm(f)
		return
	}
	if idle < limit {
		// The reply moved since the last look, so a later stall is a new one.
		w.mu.Lock()
		if w.gen == gen {
			w.told = false
		}
		w.mu.Unlock()
		again(limit - idle)
		return
	}
	if told {
		again(limit)
		return
	}
	link.Log().Warn().Str("session", session).Dur("idle", idle).Str("last", last).Bool("waited_behind", waits).
		Msg("A reply made no progress for the stall notice time")
	// The notice goes to a person: to the one whose message waits behind the reply, in those words, else to the one the reply
	// answers. A bot would take the notice for a message, so a bot on either side is passed over.
	asker := r.replier()
	notice := stallAlone
	switch {
	case waits && !latest.Bot:
		notice = stallNotice
	case asker.Bot:
		notice = ""
	}
	// A chat app that hides warnings is not told either; the stall counts as told.
	posted := notice == "" || link.shows(gatewayconfig.LeafQuietWarnings, false)
	if !posted {
		bounded, cancel := context.WithTimeout(ctx, noticeLimit)
		posted = g.warn(bounded, link, r, fmt.Sprintf(notice, strs.About(idle)))
		cancel()
	}
	w.mu.Lock()
	if w.gen == gen {
		w.told = posted
	}
	w.mu.Unlock()
	if posted {
		again(limit)
		return
	}
	again(stallAgain)
}

// warn posts a notice the chat did not ask for to r's chat, replying to nothing, and reports whether it arrived.
func (g *Gateway) warn(ctx context.Context, link *Link, r *route, text string) bool {
	r.posting.Lock()
	defer r.posting.Unlock()
	if _, _, err := g.posts(ctx, link, r.chat(), text, sending{role: Interim}); err != nil {
		link.Log().Warn().Err(err).Msg("Could not post a warning to the chat")
		return false
	}
	return true
}
