package gateway

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/status/notices"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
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
	// Streamed messages the reply being posted replaces, deleted once it lands, or nil (stream.go).
	replaced *stream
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
	// One-time code card offer held by the running turn, or nil (codecard.go).
	coding *codeCard
	// True while the running turn is quiet (Event.Quiet): the chat sees only its final reply, approvals, questions and notices.
	quiet bool
	// Text of the newest interim message the chat was not shown, posted before a question the agent asks beside it (fallback.go).
	unsaid string
	// Watch for a reply that stops making progress while a message waits behind it (watch.go).
	stall stallWatch
	// Files the tools of the running reply made for the person, and whether their audio goes out as a voice message (produced).
	made      []string
	madeVoice bool
	// Set once the running reply failed or was stopped, until the next reply starts.
	marred bool
	// Set from the moment the session goes busy until the agent names the message the reply answers (Event.Turn). A reply that
	// shows something before that takes the rule of the messages that waited (replyrule.go ruleNext).
	unruled bool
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
			g.heardSpared(ctx, f, event)
		}
		cancel()
		// Clear busy flag and clean up reply state when the follow stream ends.
		f.route.mu.Lock()
		f.route.busy = false
		f.route.mu.Unlock()
		g.stallDisarm(f)
		g.quiet(f)
		g.uncoded(f)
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

// followsLive reports whether session's events are being followed for a chat right now.
func (g *Gateway) followsLive(session string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.follows[session] != nil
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

// heardSpared takes one session event through heard. A panic gives up that event alone, and the follower goes on with the next one
// (crash.go).
func (g *Gateway) heardSpared(ctx context.Context, f *follow, event Event) {
	defer g.sparedOn(f.link, f.route, "showing a session event in its chat")
	g.heard(ctx, f, event)
}

// heard processes a single session event and updates the linked chat.
func (g *Gateway) heard(ctx context.Context, f *follow, event Event) {
	// An agent that names no message for the reply it began leaves the rule to the messages that waited, settled before the reply
	// shows anything.
	if f.unruled && (event.Message != 0 || event.Delta != "" || event.Restart || len(event.Calls) > 0) {
		f.unruled = false
		if f.route.ruleNext() {
			g.ruleSaved(ctx, f)
			g.rebindCoded(f)
		}
	}
	// Track reply progress and save any reasoning text, which a quiet turn never shows.
	g.paced(f, event)
	if event.Reasoning != "" && !f.quiet {
		g.thinks(ctx, f, event.Reasoning)
	}
	unshown := !f.stream.posted()
	switch {
	case event.Message != 0 && event.Interim && unshown && (f.quiet || !f.link.shows(gatewayconfig.LeafInterim, true)):
		// Suppress unstreamed interim messages when interim display is disabled or the turn is quiet.
		f.stream.close()
		f.stream = nil
		g.passed(ctx, f, event.Message)
		// Kept in case the agent asks a question beside it: the text is then what the person is asked to decide on.
		f.unsaid = event.Text
	case event.Message != 0:
		f.unsaid = ""
		// A bare silence marker answering a turn the agent started itself goes unsaid, whatever the chat's silence rule.
		if event.Machinery && silent(event.Text) {
			event.Text = ""
		}
		g.parted(ctx, f)
		// Speak remaining reply text aloud when voice output is enabled, unless the turn is quiet.
		if !f.quiet {
			g.readOut(ctx, f, event.Text, event.Interim)
		}
		// Finalize a streamed message in place or deliver as a new message with reasoning and footer.
		above, below := g.dressed(ctx, f, event)
		// A bot is sent the model's own words only, so no line goes under a reply to one (replyrule.go).
		if f.route.answersBot() {
			below = ""
		}
		// Files the reply's tools made for the person go out with a final reply that does not send them itself.
		if !event.Interim {
			if made := g.produced(f, event.Text); made != "" && (strings.TrimSpace(event.Text) == "" || silent(event.Text)) {
				event.Text = strings.TrimSpace(made)
			} else {
				below += made
			}
		}
		if !g.finish(ctx, f, event.Message, event.Text, event.Interim) {
			g.deliver(ctx, f.link, f.route, event.Message, event.Text, event.Interim, above, below)
			// Streamed messages the posted reply replaces go once it landed.
			g.replace(ctx, f, event.Message)
		} else if below != "" {
			g.footnote(ctx, f, below)
		}
		// A final reply delivered to a bot makes that bot's answer to it an answer to an answer (chain.go).
		if !event.Interim && strings.TrimSpace(event.Text) != "" && !silent(event.Text) {
			g.chainReplied(f)
		}
	case event.Delta != "" || event.Restart:
		// A quiet turn streams no drafts and speaks nothing live; its final message is delivered whole.
		if !f.quiet {
			g.read(ctx, f, event)
			g.grow(ctx, f, event)
		}
	case event.Notice != "":
		// Stop live TTS playback when the reply is interrupted.
		if event.Cut {
			g.readEnd(f, true)
		}
		// React to the answered user message when a reply fails. A reply someone stopped neither failed nor answered, so the
		// message only loses its working reaction.
		unmarked := false
		if event.Failed {
			unmarked = g.failed(ctx, f.link, f.route)
		} else if event.Cut {
			unmarked = g.unworking(ctx, f.link, f.route)
		}
		if unmarked {
			g.ruleSaved(ctx, f)
		}
		f.marred = f.marred || event.Failed || event.Cut
		// A failed or stopped reply keeps a hold of the bot exchange rules, and one that failed on the account starts one (chain.go).
		g.chainFailed(f, event)
		// Clear tool progress for stopped replies, but preserve progress lines on failure.
		g.halted(f, event.Cut, event.Failed)
		// Suppress agent warnings when quiet warnings is enabled.
		if event.Warning && f.link.shows(gatewayconfig.LeafQuietWarnings, false) {
			break
		}
		// Drop the empty-response retry ladder's lines, which the reply or the failure notice that ends the turn explains, and
		// direct-chat-only warnings in any chat that is not a direct one.
		if notices.Ladder(event.Notice) || !notices.Shown(notices.Kind(f.route.chat().Kind, false), event.Notice, false) {
			break
		}
		// A bot would take a failure or status notice for a message to answer, so a reply to one ends without it (replyrule.go).
		if f.route.answersBot() {
			break
		}
		g.parted(ctx, f)
		// What became of a reply is told to the person it answers, where notices go to one person; any other notice, such as what
		// a command said, goes to whoever wrote last.
		about := f.route.latest()
		if event.Failed || event.Cut || event.Warning {
			about = f.route.replier()
		}
		// Delete short notices after NoticeLife elapses.
		g.notice(ctx, f.link, f.route, event.Notice, about, event.Short)
	case event.Taken != "":
		// Stop live TTS playback when a correction redirects the reply.
		if event.Taken == TakenRedirected {
			g.readEnd(f, true)
		}
		g.parted(ctx, f)
		g.acked(ctx, f, event.Taken, event.Tip)
		// A message the running reply took in has its reply in it, so that reply's end counts as the person's activity (active.go).
		// It also holds that reply to what the message asked for (replyrule.go).
		if event.Taken == TakenSteered || event.Taken == TakenRedirected {
			ruled, human := f.route.ruleJoined()
			joined := human && f.route.replyJoined(time.Now())
			if joined || ruled {
				g.ruleSaved(ctx, f)
			}
			g.rebindCoded(f)
		}
		// A message now waits behind the running reply, so the chat is told if that reply stops making progress (watch.go).
		g.stallArm(ctx, f, true)
	case event.Standing != nil:
		f.standing = *event.Standing
	case event.Turn:
		f.unruled = false
		// A reply that begins right behind another one, such as the reply to a message that waited in the queue, ends that one in
		// the chat first: its reactions, its progress and its part in the activity clock are its own.
		moved := event.Next && g.replyOver(ctx, f)
		// A reply right behind another one claims its pending human message count before ruleTurn reconciles the turn's waiter.
		if event.Next && !event.Unasked {
			f.route.replyBegan()
		}
		// The reply is held to what the message it answers asked for, as the agent names that message (replyrule.go).
		ruled := f.route.ruleTurn(event.Answers, event.Unasked)
		f.route.mu.Lock()
		nonHuman := f.route.nonHumanTurn
		f.route.mu.Unlock()
		// Releases any claimed human message count when the turn is unasked or non-human (active.go).
		unasked := (event.Unasked || nonHuman) && f.route.replyUnasked()
		// The route is saved when that rule or the activity clock moved, so a restart finds both as they are.
		if ruled || moved || unasked {
			g.ruleSaved(ctx, f)
		}
		switch {
		case event.Next:
			g.replyStarts(ctx, f, event.Quiet)
		case f.replying && !f.quiet && f.route.answersBot():
			// The first reply of the stretch turned out to answer a bot's message, which is shown the final reply only.
			g.replyStarts(ctx, f, true)
		case f.replying && f.quiet && !event.Quiet && !f.route.answersBot():
			// Restores normal display when a displaced bot starter had quieted the turn at Busy.
			g.replyStarts(ctx, f, false)
		}
		if event.Unasked || nonHuman {
			g.uncoded(f)
		} else if !event.Next {
			g.rebindCoded(f)
		}
	case event.Busy:
		// Which message the reply answers is told with its turn (Event.Turn), so the rule in force stays until then. Whether it
		// answers a person is settled once, when it begins (active.go).
		f.unruled = true
		if !f.replying {
			f.route.replyBegan()
		}
		g.replyStarts(ctx, f, event.Quiet)
	case event.Activity != "":
		if !f.quiet {
			g.busied(f, event.Activity)
			g.labour(ctx, f, WorkLong)
		}
	case event.Idle:
		g.stallDisarm(f)
		f.unsaid, f.unruled = "", false
		f.route.mu.Lock()
		f.route.busy = false
		f.route.mu.Unlock()
		moved := g.replyOver(ctx, f)
		f.quiet = false
		// Post closing summary line when summary display is enabled.
		if event.Summary != "" && f.link.shows(gatewayconfig.LeafSummary, false) && !f.route.answersBot() {
			g.tell(ctx, f.link, f.route, event.Summary)
		}
		// The next reply answers the messages that waited behind this one and got no reply of their own (replyrule.go). The route
		// is saved when that rule or the activity clock moved, so a restart neither counts the time the reply took as time away
		// nor delivers the next reply by the rule of this one (active.go).
		if ruled := f.route.ruleRest(f.marred); ruled || moved {
			g.ruleSaved(ctx, f)
		}
		f.marred = false
	case event.Continued != "":
		// What the messages behind the running reply ask goes with them into the session that continues this one (replyrule.go).
		f.route.mu.Lock()
		before := f.route.Session
		f.route.mu.Unlock()
		f.route.ruleCarried(before, event.Continued)
		g.moved(ctx, f, event.Continued)
		g.recoded(f)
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
	// Remember the files this reply's tools made for the person; calls replayed outside a running reply are history.
	for _, call := range event.Calls {
		if f.replying && call.Ended && !call.Failed && len(call.Made) > 0 {
			f.made, f.madeVoice = append(f.made, call.Made...), f.madeVoice || call.Voice
		}
	}
	// Update task cards, progress trails, and status lines for tool call events, which a quiet turn does not show.
	if len(event.Calls) > 0 && !f.quiet {
		g.tasked(ctx, f, event.Calls)
		g.trailed(ctx, f, event.Calls)
		g.doing(ctx, f, event.Calls)
	}
}

// replyStarts begins a reply in the chat: the stall watch, the kept interim text and the files its tools make start over, and its
// progress is shown unless the turn is quiet. It runs for the reply that takes a session out of idle and for each reply that begins
// right behind another one; run again for a reply already begun, it only applies the quiet mark it is given.
func (g *Gateway) replyStarts(ctx context.Context, f *follow, quiet bool) {
	g.stallDisarm(f)
	f.unsaid, f.made, f.madeVoice, f.marred = "", nil, false, false
	// Reset prior reply artifacts and initialize progress tracking.
	g.untask(ctx, f)
	g.untrail(ctx, f, false)
	g.unwork(ctx, f, false)
	g.afresh(ctx, f.link, f.route)
	// A reply a bot started shows that bot the final reply only: progress, drafts and interim text are more messages for it to
	// answer (replyrule.go).
	f.replying, f.thought, f.quiet = true, "", quiet || f.route.answersBot()
	f.route.mu.Lock()
	f.route.busy = true
	behind := f.route.Next != nil
	f.route.mu.Unlock()
	// The chat is told if this reply stops making progress, before the agent's liveness limit stops it, in the words for a message
	// that waits when one still waits behind this reply (watch.go).
	g.stallArm(ctx, f, behind)
	if f.quiet {
		// A quiet turn keeps its progress record for the reply's footer but shows no typing, work cues or long-running notices,
		// and ends the ones a reply showed before it turned out to be quiet.
		g.quiet(f)
		g.labour(ctx, f, WorkEnded)
		f.work = &work{began: time.Now()}
	} else {
		g.began(f)
		g.writing(ctx, f)
		g.labour(ctx, f, WorkBegan)
	}
	g.coded(f)
}

// replyOver ends a reply in the chat: when the session goes idle, and when it goes straight on to the next reply, which then starts
// with nothing of this one. It reports whether the saved route changed: the reply moved the clock the idle and daily resets count
// from, which a reply that answered a person does (active.go), or ended the working reaction of the messages it answered.
func (g *Gateway) replyOver(ctx context.Context, f *follow) bool {
	// A reply that ended without failing or stopping lifts a hold of the bot exchange rules (chain.go).
	g.chainEnded(f)
	if !f.quiet {
		g.labour(ctx, f, WorkEnded)
	}
	g.readEnd(f, false)
	g.parted(ctx, f)
	g.unshow(ctx, f, false)
	g.quiet(f)
	g.uncoded(f)
	g.untask(ctx, f)
	g.untrail(ctx, f, true)
	g.unwork(ctx, f, true)
	unmarked := g.finished(ctx, f.link, f.route)
	// A reply that ended well settles the interrupted turn a restart left on the route (routing.go).
	if !f.marred {
		g.uncut(ctx, f.link, f.route)
	}
	// A chat met for the first time learns, after its first reply, how to set a home chat where none is set (firsts.go).
	g.homeTipped(ctx, f)
	return f.route.replyEnded(time.Now()) || unmarked
}

// produced returns the MEDIA lines for the files the running reply's tools made for the person that text, its final reply, does
// not send itself, and forgets them. A tool's file reaches the chat only when the reply names it, and a model often answers "here it
// is" without doing so; the files of an earlier reply never ride a later one, since each reply starts the list over.
func (g *Gateway) produced(f *follow, text string) string {
	made, voice := f.made, f.madeVoice
	f.made, f.madeVoice = nil, false
	if len(made) == 0 {
		return ""
	}
	sent := g.mediaHosts(f.link.Config, text)
	var b strings.Builder
	var kept []string
	for _, path := range made {
		if path = strings.TrimSpace(path); path == "" {
			continue
		}
		clean := filepath.Clean(path)
		if strings.Contains(text, path) || sent[clean] || slices.Contains(kept, clean) {
			continue
		}
		kept = append(kept, clean)
		b.WriteString("\nMEDIA:" + tagged(path))
	}
	if b.Len() == 0 {
		return ""
	}
	if voice && !strings.Contains(text, asVoice) {
		b.WriteString("\n" + asVoice)
	}
	return b.String()
}

// mediaHosts returns the host paths of local files referenced by MEDIA tags in text, mapping
// sandbox paths back to host paths so files already emitted by tools are not sent twice.
func (g *Gateway) mediaHosts(cfg *config.Config, text string) map[string]bool {
	out := map[string]bool{}
	if !strings.Contains(text, "MEDIA:") {
		return out
	}
	MediaTags(text, func(tag, named, cut string) string {
		for _, candidate := range []string{named, cut} {
			// Map sandbox-relative ~ paths before expanding against the local host's home directory.
			path := ""
			if g.terminal != nil {
				path = g.terminal.Hosted(cfg, candidate)
			}
			if path == "" {
				path = fsx.ExpandHome(candidate)
			}
			if filepath.IsAbs(path) {
				out[filepath.Clean(path)] = true
			}
		}
		return tag
	})
	return out
}

// latest returns the person who wrote last in the route's chat.
func (r *route) latest() Person {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.User
}

// tell posts a non-transcript message (for example command output) to the route's chat.
func (g *Gateway) tell(ctx context.Context, link *Link, r *route, text string) {
	g.notice(ctx, link, r, text, r.latest(), false)
}

// brief posts a short notice that is deleted after NoticeLife.
func (g *Gateway) brief(ctx context.Context, link *Link, r *route, text string) {
	g.notice(ctx, link, r, text, r.latest(), true)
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
		defer g.spared(f.link, "refreshing a chat's typing indicator")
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
	// The messages that waited behind the replaced session's reply run in the new one, and so does what they ask (replyrule.go).
	r.ruleCarried(old, session)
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
			r.mu.Lock()
			if r.Replaced != nil && r.Replaced.Message == id {
				r.Replaced.refused = true
			}
			r.mu.Unlock()
		} else {
			// Mirror delivered text into shared group chat context.
			shown, _ := g.media(link.Config, terminal.RedactChat(link.Config, text))
			g.posted(ctx, link, r, chat, sent.IDs, shown)
			r.replied(sent.IDs, id)
			g.clearReplaced(ctx, link, r, id)
		}
	} else {
		r.mu.Lock()
		if r.Replaced != nil && r.Replaced.Message == id {
			r.Replaced.refused = true
		}
		r.mu.Unlock()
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

// replied records the chat message IDs posted for transcript row id, so reactions on them are stored against that row.
func (r *route) replied(posted []string, id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, each := range posted {
		if each != "" {
			r.Replied = append(r.Replied, replyPost{ID: each, Message: id})
		}
	}
	if over := len(r.Replied) - takenKept; over > 0 {
		r.Replied = r.Replied[over:]
	}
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
		// The messages that waited behind the reply go along into the session that continues it (replyrule.go).
		r.ruleCarried(session, tip)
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
	// answering is set while the rows read belong to the reply to a chat message, and ended once the last words of such a reply
	// were delivered here: its end counts as that person's activity, as the end of a reply followed live does (active.go).
	answering, ended := false, false
	for _, message := range messages {
		if message.GetRemoved() {
			continue
		}
		person := message.GetRole() == sessionsv1.Role_ROLE_USER
		if person {
			answering = message.GetPlatformId() != ""
		}
		words := message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(message.GetText()) != ""
		interim := len(message.GetToolCalls()) > 0
		if message.GetId() <= sent {
			answering = answering && !(words && !interim)
			continue
		}
		// The replies behind a chat message that still waited are held to that message, as a reply that begins live is: several
		// replies written while the chat app was away or icebath was down each answer their own message (replyrule.go).
		if person {
			// A session that is followed live tells the start of each reply itself, in step with what it delivers.
			if asked := message.GetPlatformId(); asked != "" && !g.followsLive(session) && r.waits(asked) && r.ruleTurn(asked, false) {
				if err := g.save(ctx, link.Config, r); err != nil {
					link.Log().Debug().Str("session", session).Err(err).Msg("Could not save what a chat's next reply owes")
				}
			}
			continue
		}
		if !words {
			continue
		}
		// Stop on delivery failure to preserve message ordering.
		if !g.deliver(ctx, link, r, message.GetId(), message.GetText(), interim, "", "") {
			break
		}
		if answering && !interim {
			answering, ended = false, true
		}
	}
	if ended && !g.followsLive(session) {
		r.replyCaughtUp(time.Now(), !answering)
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Debug().Str("session", session).Err(err).Msg("Could not save when a chat was last active")
		}
	}
}

// resumeWaits are the waits before each further try at restoring a link's chats after the session store failed the first one.
var resumeWaits = [...]time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// resume restores a connected link's chats: their saved routes, the replies an interrupted turn left, and the watch on the session
// store that delivers what sessions write. A store that fails it is a failed recovery, not a failed connection: the link stays
// connected and the restore is tried again in the background until it works, the tries run out, or the link closes.
func (g *Gateway) resume(link *Link) {
	if g.resumed(link) {
		return
	}
	g.background(func() {
		for _, wait := range resumeWaits {
			timer := time.NewTimer(wait)
			select {
			case <-link.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if g.resumed(link) {
				link.Log().Info().Msg("Restored this chat app's chats after the session store failed at first")
				return
			}
		}
		link.Log().Error().Msg("Gave up restoring this chat app's chats: a chat is restored by its next message, and all of them when " +
			"the chat app reconnects")
	})
}

// resumed loads persisted routes, recovers interrupted turns, catches up transcripts, and watches for store changes. It reports false
// when the session store could not be read, having started nothing.
func (g *Gateway) resumed(link *Link) bool {
	store, err := g.store(link.Config)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Could not open the session store to restore chat app routes")
		return false
	}
	routes, err := g.load(link.ctx, link)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Could not load chat app routes")
		return false
	}
	for _, r := range routes {
		g.interrupted(link.ctx, link, r)
		g.crashLeft(link.ctx, link, r)
		g.catchUp(link.ctx, link, r)
		g.followed(link, r, false)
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
	return true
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
