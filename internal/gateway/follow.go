package gateway

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// typingEvery is how often typing indicators are refreshed while a reply is running.
const typingEvery = 4 * time.Second

// firstBehind and lastBehind bound exponential backoff when catching up a failed chat delivery.
const (
	firstBehind = 10 * time.Second
	lastBehind  = firstBehind << (authority.ObligationMaxAttempts - 1)
)

// follow streams events from an active session to its linked chat.
type follow struct {
	link   *Link
	route  *route
	cancel context.CancelFunc
	// Stops the typing indicator loop when no reply is active.
	typing context.CancelFunc
	// Active streaming reply state, or nil (stream.go).
	stream *stream
	// Active live TTS reader state, or nil (voice.go).
	reading *reading
	// Tracks whether live-speech work cues have been sent for the reply.
	labouring, long bool
	// Active reply flag and task card state, or nil before the first tool call (tasks.go).
	replying bool
	card     *card
	// Tool progress trail state, or nil before the first tool call (trail.go).
	trail *trail
	// Active reply metadata, captured model reasoning, and session status (display.go).
	work     *work
	thought  string
	standing Standing
	// Optional callback invoked after the follow ends, such as exhausted-session rollover.
	after func()
}

// followed starts following r's session if not already followed; hold attaches an unloaded session.
func (g *Gateway) followed(link *Link, r *route, hold bool) {
	agent, ok := g.agent()
	if !ok {
		return
	}
	r.mu.Lock()
	session, moved := r.Session, r.moved
	r.mu.Unlock()
	// Skip routes moved to another profile.
	if moved != "" {
		return
	}
	g.mu.Lock()
	if _, following := g.follows[session]; following || link.ctx.Err() != nil {
		g.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(link.ctx)
	f := &follow{link: link, route: r, cancel: cancel}
	g.follows[session] = f
	g.mu.Unlock()
	// Abort if the route moved to another profile while registering the follower.
	r.mu.Lock()
	moved = r.moved
	r.mu.Unlock()
	if moved != "" {
		cancel()
		g.mu.Lock()
		if g.follows[session] == f {
			delete(g.follows, session)
		}
		g.mu.Unlock()
		return
	}
	events, err := agent.Follow(ctx, session, hold)
	if err != nil || events == nil {
		cancel()
		g.mu.Lock()
		if g.follows[session] == f {
			delete(g.follows, session)
		}
		g.mu.Unlock()
		if err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Warn().Str("session", session).Err(err).Msg("Could not follow chat session")
		}
		return
	}
	g.background(func() {
		for event := range events {
			g.heard(ctx, f, event)
		}
		cancel()
		// Clear busy flag and clean up reply state when the follow stream ends.
		f.route.mu.Lock()
		f.route.busy = false
		f.route.mu.Unlock()
		g.quiet(f)
		g.labour(link.ctx, f, WorkEnded)
		g.untask(link.ctx, f)
		g.untrail(link.ctx, f, false)
		g.unwork(link.ctx, f, false)
		g.readEnd(f, true)
		// Flush any streamed reply from the transcript after catch-up completes.
		g.unshow(link.ctx, f, true)
		g.mu.Lock()
		// Remove by value because compression may have updated the session ID key.
		for id, following := range g.follows {
			if following == f {
				delete(g.follows, id)
			}
		}
		g.mu.Unlock()
		// Catch up on any messages missed before the follow closed.
		if link.ctx.Err() == nil {
			g.catchUp(link.ctx, link, r)
		}
		if f.after != nil {
			f.after()
		}
	})
}

// Attend ensures the session for profile is actively followed so out-of-band prompts reach its chat.
func (g *Gateway) Attend(profile, session string) bool {
	link, r, ok := g.chatting(profile, session)
	if !ok {
		return false
	}
	g.followed(link, r, true)
	return true
}

// unfollowSession stops following session.
func (g *Gateway) unfollowSession(session string) {
	g.mu.Lock()
	f := g.follows[session]
	delete(g.follows, session)
	g.mu.Unlock()
	if f != nil {
		f.cancel()
	}
}

// unfollow stops following all sessions associated with link.
func (g *Gateway) unfollow(link *Link) {
	g.mu.Lock()
	var gone []*follow
	for id, f := range g.follows {
		if f.link == link {
			gone = append(gone, f)
			delete(g.follows, id)
		}
	}
	g.mu.Unlock()
	for _, f := range gone {
		f.cancel()
	}
}

// heard processes a single session event and updates the linked chat.
func (g *Gateway) heard(ctx context.Context, f *follow, event Event) {
	// Track reply progress and save any reasoning text.
	g.paced(f, event)
	if event.Reasoning != "" {
		g.thinks(ctx, f, event.Reasoning)
	}
	unshown := f.stream == nil || len(f.stream.ids) == 0
	switch {
	case event.Message != 0 && event.Interim && unshown && !f.link.shows(gatewayconfig.LeafInterim, true):
		// Suppress unstreamed interim messages when interim display is disabled.
		f.stream = nil
		g.passed(ctx, f, event.Message)
	case event.Message != 0:
		g.parted(ctx, f)
		// Speak remaining reply text aloud when voice output is enabled.
		g.readOut(ctx, f, event.Text, event.Interim)
		// Finalize a streamed message in place or deliver as a new message with reasoning and footer.
		above, below := g.dressed(ctx, f, event)
		if !g.finish(ctx, f, event.Message, event.Text, event.Interim) {
			g.deliver(ctx, f.link, f.route, event.Message, event.Text, event.Interim, above, below)
		} else if below != "" {
			g.footnote(ctx, f, below)
		}
	case event.Delta != "" || event.Restart:
		g.read(ctx, f, event)
		g.grow(ctx, f, event)
	case event.Notice != "":
		// Stop live TTS playback when the reply is interrupted.
		if event.Cut {
			g.readEnd(f, true)
		}
		// React to the answered user message when a reply fails.
		if event.Failed {
			g.failed(ctx, f.link, f.route)
		}
		// Clear tool progress for stopped replies, but preserve progress lines on failure.
		g.halted(f, event.Cut, event.Failed)
		// Suppress agent warnings when quiet warnings is enabled.
		if event.Warning && f.link.shows(gatewayconfig.LeafQuietWarnings, false) {
			break
		}
		g.parted(ctx, f)
		// Delete short notices after NoticeLife elapses.
		if event.Short {
			g.brief(ctx, f.link, f.route, event.Notice)
		} else {
			g.tell(ctx, f.link, f.route, event.Notice)
		}
	case event.Taken != "":
		// Stop live TTS playback when a correction redirects the reply.
		if event.Taken == TakenRedirected {
			g.readEnd(f, true)
		}
		g.parted(ctx, f)
		g.acked(ctx, f, event.Taken, event.Tip)
	case event.Standing != nil:
		f.standing = *event.Standing
	case event.Busy:
		// Reset prior reply artifacts and initialize progress tracking.
		g.untask(ctx, f)
		g.untrail(ctx, f, false)
		g.unwork(ctx, f, false)
		g.afresh(ctx, f.link, f.route)
		f.replying, f.thought = true, ""
		f.route.mu.Lock()
		f.route.busy = true
		f.route.mu.Unlock()
		g.began(f)
		g.writing(ctx, f)
		g.labour(ctx, f, WorkBegan)
	case event.Activity != "":
		g.busied(f, event.Activity)
		g.labour(ctx, f, WorkLong)
	case event.Idle:
		f.route.mu.Lock()
		f.route.busy = false
		f.route.mu.Unlock()
		g.labour(ctx, f, WorkEnded)
		g.readEnd(f, false)
		g.parted(ctx, f)
		g.unshow(ctx, f, false)
		g.quiet(f)
		g.untask(ctx, f)
		g.untrail(ctx, f, true)
		g.unwork(ctx, f, true)
		g.finished(ctx, f.link, f.route)
		// Post closing summary line when summary display is enabled.
		if event.Summary != "" && f.link.shows(gatewayconfig.LeafSummary, false) {
			g.tell(ctx, f.link, f.route, event.Summary)
		}
	case event.Continued != "":
		g.moved(ctx, f, event.Continued)
	case event.Exhausted:
		g.exhausted(f)
	case event.Prompted:
		if len(event.Approvals) > 0 {
			g.parted(ctx, f)
		}
		g.prompt(ctx, f, event.Approvals)
	case event.Asked:
		if event.Questions != nil {
			g.parted(ctx, f)
		}
		g.ask(ctx, f, event.Questions)
	}
	// Update task cards, progress trails, and status lines for tool call events.
	if len(event.Calls) > 0 {
		g.tasked(ctx, f, event.Calls)
		g.trailed(ctx, f, event.Calls)
		g.doing(ctx, f, event.Calls)
	}
}

// tell posts a non-transcript message (for example command output) to the route's chat.
func (g *Gateway) tell(ctx context.Context, link *Link, r *route, text string) {
	r.mu.Lock()
	user := r.User
	r.mu.Unlock()
	g.notice(ctx, link, r, text, user, false)
}

// brief posts a short notice that is deleted after NoticeLife.
func (g *Gateway) brief(ctx context.Context, link *Link, r *route, text string) {
	r.mu.Lock()
	user := r.User
	r.mu.Unlock()
	g.notice(ctx, link, r, text, user, true)
}

// notice posts a non-transcript message to the route's chat, optionally targeting a user privately or auto-deleting.
func (g *Gateway) notice(ctx context.Context, link *Link, r *route, text string, about Person, fades bool) {
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	private, chat := r.private, r.Chat
	r.private = ""
	r.mu.Unlock()
	how := sending{reply: private, private: private != ""}
	if !how.private {
		how.to = privy(link, chat, about)
		how.private = how.to.ID != ""
	}
	sent, _, err := g.posts(ctx, link, chat, text, how)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Could not send session notice to chat")
		return
	}
	if fades {
		g.fade(link, chat, sent)
	}
}

// fade schedules deletion of a short notice after NoticeLife on connections that support Deleter.
func (g *Gateway) fade(link *Link, chat Chat, sent Sent) {
	life := link.Config.GetDuration(gatewayconfig.NoticeLife)
	if life <= 0 || len(sent.IDs) == 0 {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	deleter, ok := conn.(Deleter)
	if !ok {
		return
	}
	g.background(func() {
		timer := time.NewTimer(life)
		defer timer.Stop()
		select {
		case <-link.ctx.Done():
			return
		case <-timer.C:
		}
		for _, id := range sent.IDs {
			if id == "" {
				continue
			}
			if err := deleter.Delete(link.ctx, chat, id); err != nil {
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not delete expired short notice")
			}
		}
	})
}

// reply posts a notice directly replying to message, privately when configured.
func (g *Gateway) reply(ctx context.Context, link *Link, message Message, text string, fades bool) error {
	how := sending{reply: message.ID, private: message.Private}
	if !how.private {
		how.to = privy(link, message.Chat, message.From)
		how.private = how.to.ID != ""
	}
	sent, _, err := g.posts(ctx, link, message.Chat, text, how)
	if err == nil && fades {
		g.fade(link, message.Chat, sent)
	}
	return err
}

// privy returns person when group notices should be delivered privately, or zero Person otherwise.
func privy(link *Link, chat Chat, person Person) Person {
	if person.ID == "" || cmp.Or(chat.Kind, Direct) == Direct ||
		link.Config.GetString(gatewayconfig.NoticeDelivery(link.Platform.Name)) != gatewayconfig.NoticePrivate {
		return Person{}
	}
	return person
}

// chat returns the route's current Chat snapshot.
func (r *route) chat() Chat {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Chat
}

// writing starts refreshing the platform typing indicator until the reply ends.
func (g *Gateway) writing(ctx context.Context, f *follow) {
	conn, err := f.link.connection()
	// Skip if typing indicator display is disabled.
	if err != nil || !f.link.shows(gatewayconfig.LeafTyping, true) {
		return
	}
	typer, ok := conn.(Typer)
	if !ok || f.typing != nil {
		return
	}
	typing, stop := context.WithCancel(ctx)
	f.typing = stop
	chat := f.route.chat()
	go func() {
		tick := time.NewTicker(typingEvery)
		defer tick.Stop()
		for {
			typer.Typing(typing, chat)
			select {
			case <-typing.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// quiet stops the typing indicator loop.
func (g *Gateway) quiet(f *follow) {
	if f.typing != nil {
		f.typing()
		f.typing = nil
	}
}

// moved updates the route and follow mapping when compression advances the session ID.
func (g *Gateway) moved(ctx context.Context, f *follow, session string) {
	r := f.route
	r.mu.Lock()
	old := r.Session
	r.Session = session
	r.mu.Unlock()
	g.mu.Lock()
	if g.follows[old] == f {
		delete(g.follows, old)
	}
	g.follows[session] = f
	g.mu.Unlock()
	if err := g.save(ctx, f.link.Config, r); err != nil {
		f.link.Log().Warn().Str("session", session).Err(err).Msg("Could not save updated chat session")
	}
}

// Notices posted after rolling over a session that exceeded the context limit.
const (
	outgrownAgain   = "🔄 Continuing in a new session, which will re-run your last message. Use /resume to return to the previous session."
	outgrownCarried = "🔄 Continuing in a new session with your queued messages. Use /resume to return to the previous session."
	outgrownNext    = "🔄 Continuing in a new session on your next message. Use /resume to return to the previous session."
)

func outgrownNote(grown Outgrowth) string {
	switch {
	case grown.Again:
		return outgrownAgain
	case grown.Carried > 0:
		return outgrownCarried
	}
	return outgrownNext
}

// exhausted prepares a new session after context-window exhaustion, transferring queued work once this follow ends.
func (g *Gateway) exhausted(f *follow) {
	link, r := f.link, f.route
	if f.after != nil {
		return
	}
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	agent, ok := g.agent()
	if !ok {
		if _, err := g.renew(link.ctx, link, r, session, sessions.EndReset); err != nil {
			link.Log().Warn().Str("session", session).Err(err).Msg("Could not reset chat after session exceeded context limit")
		}
		return
	}
	next, err := g.reopen(link.ctx, link, r, session)
	if next == "" {
		// Fall back to continuing in the existing session.
		if _, err := agent.Outgrown(context.WithoutCancel(link.ctx), session, ""); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Debug().Str("session", session).Err(err).Msg("Could not resume queued work in exhausted session")
		}
	}
	if err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("Could not reset chat after session exceeded context limit")
	}
	if next != "" {
		f.after = func() { g.outgrown(link, r, agent, session, next) }
	}
}

// reopen creates and binds a replacement session for from, returning empty if the route moved concurrently.
func (g *Gateway) reopen(ctx context.Context, link *Link, r *route, from string) (string, error) {
	store, err := g.store(link.Config)
	if err != nil {
		return "", err
	}
	session, err := g.open(ctx, link.Config, store, r)
	if err != nil {
		return "", err
	}
	old, moved, ok := r.restart(session, from)
	switch {
	case !ok:
		unmade(ctx, link, store, session)
		return "", nil
	case moved:
		return "", nil
	}
	g.unfollowSession(old)
	return session, nil
}

// outgrown configures the replacement session, transfers queued messages from the old session, and notifies the chat.
func (g *Gateway) outgrown(link *Link, r *route, agent Agent, from, next string) {
	ctx := context.WithoutCancel(link.ctx)
	g.tune(ctx, link, r, agent)
	g.followed(link, r, true)
	grown, err := agent.Outgrown(ctx, from, next)
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", from).Err(err).Msg("Could not transfer queued work after session exceeded context limit")
	}
	// Reply directly to the retried user message in the chat.
	if grown.Again && grown.Message != "" {
		r.mu.Lock()
		if r.Session == next && r.Asked == "" {
			r.Asked = grown.Message
		}
		r.mu.Unlock()
	}
	if store, err := g.store(link.Config); err == nil {
		used(ctx, link, store, next)
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("session", next).Err(err).Msg("Could not save replacement chat session")
	}
	link.Log().Info().Str("session", from).Str("next", next).Bool("again", grown.Again).Int("carried", grown.Carried).
		Msg("Started new session after context window limit")
	g.tell(ctx, link, r, outgrownNote(grown))
}

// deliver sends a session message to the route's chat once, recording delivery obligations and updating r.Sent.
func (g *Gateway) deliver(ctx context.Context, link *Link, r *route, id int64, text string, interim bool, above, below string) bool {
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	if id <= r.Sent {
		r.mu.Unlock()
		return true
	}
	chat, asked, session := r.Chat, r.Asked, r.Session
	// Resume a partially delivered multi-part post from where it stopped.
	from := progress{Message: id}
	if r.Partly != nil && r.Partly.Message == id {
		from = *r.Partly
		above, below = cmp.Or(above, from.Above), cmp.Or(below, from.Below)
	}
	from.Above, from.Below = above, below
	r.mu.Unlock()
	// Skip plain delivery for interrupted answers queued for boot-sweep recovery with a restart marker.
	if !interim && link.crashedAt(r) == id {
		r.mu.Lock()
		r.Asked, r.behind, r.waited = "", time.Time{}, 0
		r.unpart(id)
		r.mu.Unlock()
		g.caughtUp(ctx, link, r, id)
		return true
	}
	stored := text
	if text = r.voiced(text, interim); strings.TrimSpace(text) != "" {
		// Resolve sandbox paths and extract bare-path attachments for final replies.
		text = g.fetched(ctx, link.Config, session, text)
		if !interim {
			text = g.bare(ctx, link, r, session, text)
		}
		quiet := interim && link.Config.GetString(gatewayconfig.Notifications(link.Platform.Name)) == gatewayconfig.NotifyImportant
		// Synthesize voice output with secrets redacted when voice replies are enabled.
		spoken := g.aloud(ctx, link, r, chat, terminal.RedactChat(link.Config, text), interim)
		defer discard(spoken)
		role := Answer
		if interim {
			role = Interim
		}
		how := sending{reply: asked, quiet: quiet, role: role, from: from}
		markdown := above + text + below
		owed := ""
		if !interim {
			// Record the obligation and advance r.Sent before the first send so crashes use the restart marker.
			if owed = g.owe(ctx, link, r, chat, id, stored, markdown); owed != "" {
				g.caughtUp(ctx, link, r, id)
			}
		}
		sent, made, err := g.posts(ctx, link, chat, markdown, how, spoken...)
		g.paid(ctx, link, owed, err)
		if err != nil {
			var refused *Refusal
			if !errors.As(err, &refused) {
				r.mu.Lock()
				r.Partly = &made
				if owed != "" {
					// Clear reply target; the ledger will retry from the partial delivery state.
					r.Asked = ""
				}
				r.mu.Unlock()
				if owed == "" {
					link.late(r)
				}
				if err := g.save(ctx, link.Config, r); err != nil {
					link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not save reply delivery progress")
				}
				if owed != "" {
					link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Reply delivery failed; ledger will retry")
					return true
				}
				link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Reply delivery failed; catch-up will retry remaining parts")
				return false
			}
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Reply permanently rejected by chat app")
		} else {
			// Mirror delivered text into shared group chat context.
			shown, _ := g.media(link.Config, terminal.RedactChat(link.Config, text))
			g.posted(ctx, link, r, chat, sent.IDs, shown)
			// Track posted message IDs for reply reaction storage.
			r.mu.Lock()
			for _, posted := range sent.IDs {
				if posted != "" {
					r.Replied = append(r.Replied, replyPost{ID: posted, Message: id})
				}
			}
			if over := len(r.Replied) - takenKept; over > 0 {
				r.Replied = r.Replied[over:]
			}
			r.mu.Unlock()
		}
	}
	// Mark thread as engaged so follow-up messages do not require an @mention.
	if chat.Thread != "" && chat.Kind != Direct {
		g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
	}
	r.mu.Lock()
	// Only the first message in a reply quotes the user's message.
	r.Asked, r.behind, r.waited = "", time.Time{}, 0
	r.unpart(id)
	r.mu.Unlock()
	g.caughtUp(ctx, link, r, id)
	return true
}

// unpart clears partial delivery progress once a message is sent or superseded. Caller must hold r.mu.
func (r *route) unpart(id int64) {
	if r.Partly != nil && (r.Partly.Message == id || r.Partly.Message > r.Sent) {
		r.Partly = nil
	}
}

// caughtUp advances r.Sent to id and persists the route. Caller must hold r.posting.
func (g *Gateway) caughtUp(ctx context.Context, link *Link, r *route, id int64) {
	r.mu.Lock()
	if id > r.Sent {
		r.Sent = id
	}
	chat := r.Chat
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not save chat sent cursor")
	}
}

// late schedules an exponential backoff retry on r, returning false after authority.ObligationMaxAttempts retries.
func (r *route) late() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waited >= lastBehind {
		r.behind = time.Time{}
		return false
	}
	r.waited = max(2*r.waited, firstBehind)
	r.behind = time.Now().Add(r.waited)
	return true
}

// catchUp delivers unsent assistant messages from the route's session transcript to its chat.
func (g *Gateway) catchUp(ctx context.Context, link *Link, r *route) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	r.mu.Lock()
	session, sent := r.Session, r.Sent
	r.mu.Unlock()
	// Follow compression chains to the latest session.
	if tip, err := store.Tip(ctx, session); err == nil && tip != "" && tip != session {
		r.mu.Lock()
		r.Session, session = tip, tip
		r.mu.Unlock()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("session", tip).Err(err).Msg("Could not save updated chat session")
		}
	}
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return
	}
	for _, message := range messages {
		if message.GetId() <= sent || message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetRemoved() {
			continue
		}
		if strings.TrimSpace(message.GetText()) == "" {
			continue
		}
		// Stop on delivery failure to preserve message ordering.
		if !g.deliver(ctx, link, r, message.GetId(), message.GetText(), len(message.GetToolCalls()) > 0, "", "") {
			return
		}
	}
}

// resume loads persisted routes, recovers interrupted turns, catches up transcripts, and watches for store changes.
func (g *Gateway) resume(link *Link) {
	routes, err := g.load(link.ctx, link)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Could not load chat app routes")
	}
	for _, r := range routes {
		g.interrupted(link.ctx, link, r)
		g.crashLeft(link.ctx, link, r)
		g.catchUp(link.ctx, link, r)
		g.followed(link, r, false)
	}
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	changes, stop := store.Subscribe()
	woken := link.wakes()
	g.background(func() {
		defer stop()
		// Run a timer only while a chat is behind, enforcing a minimum retry floor of firstBehind.
		var floor time.Time
		for {
			var timer *time.Timer
			var due <-chan time.Time
			if next := g.behindUntil(link); !next.IsZero() {
				if next.Before(floor) {
					next = floor
				}
				timer = time.NewTimer(time.Until(next))
				due = timer.C
			}
			floor = time.Time{}
			open := true
			select {
			case <-link.ctx.Done():
			case ids, ok := <-changes:
				if open = ok; ok {
					g.changed(link, store, ids)
				}
			case <-woken:
			case <-due:
				for _, r := range g.known(link) {
					r.mu.Lock()
					late := !r.behind.IsZero() && !r.behind.After(time.Now())
					r.mu.Unlock()
					if late {
						g.catchUp(link.ctx, link, r)
					}
				}
				floor = time.Now().Add(firstBehind)
			}
			if timer != nil {
				timer.Stop()
			}
			if link.ctx.Err() != nil || !open {
				return
			}
		}
	})
}

// behindUntil returns when the link's first late chat catches up again, or zero while no chat is late.
func (g *Gateway) behindUntil(link *Link) time.Time {
	var next time.Time
	for _, r := range g.known(link) {
		r.mu.Lock()
		at := r.behind
		r.mu.Unlock()
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next
}

// changed syncs routes for sessions in ids, or all routes if ids is empty.
func (g *Gateway) changed(link *Link, store sessions.Store, ids []string) {
	if _, err := link.connection(); err != nil {
		return
	}
	for _, r := range g.known(link) {
		r.mu.Lock()
		session, stamp := r.Session, r.stamp
		r.mu.Unlock()
		if len(ids) > 0 {
			named := false
			for _, id := range ids {
				named = named || id == session
			}
			if !named {
				continue
			}
		}
		found, err := store.Get(link.ctx, session)
		if err != nil {
			continue
		}
		g.retitle(link.ctx, link, r, found)
		// Follow compression chains when a session ends in compression.
		active := found.GetUpdated().AsTime()
		if active.Equal(stamp) && found.GetEndReason() != sessions.EndCompression {
			continue
		}
		g.followed(link, r, false)
		g.catchUp(link.ctx, link, r)
		r.mu.Lock()
		if r.behind.IsZero() {
			r.stamp = active
		}
		r.mu.Unlock()
	}
}
