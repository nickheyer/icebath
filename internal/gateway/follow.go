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

// How often a chat is told that the agent is writing while a reply runs, which apps stop showing after a few seconds
const typingEvery = 4 * time.Second

// The first wait before a chat is brought up to its session again after a send to it failed, and the last of the waits, each twice the
// one before
const (
	firstBehind = 10 * time.Second
	lastBehind  = firstBehind << (authority.ObligationMaxAttempts - 1)
)

// A session followed for its chat: what the agent tells of it goes to the chat as it happens
type follow struct {
	link   *Link
	route  *route
	cancel context.CancelFunc
	// Ends the telling that the agent is writing, nil while no reply runs
	typing context.CancelFunc
	// The reply being written as the chat sees it grow, nil while none shows (stream.go)
	stream *stream
	// The reply being read aloud while it is written, nil while none is (voice.go)
	reading *reading
	// The connection was told that the bot works on a reply the chat hears, and that the reply takes more than writing
	labouring, long bool
	// A reply runs, the session having said it began one, and the card of tasks its tool calls show on, nil before its first call
	// (tasks.go)
	replying bool
	card     *card
	// The lines the tool calls of the reply under way show as, nil before its first call (trail.go)
	trail *trail
	// What the reply under way does, nil while none runs, the last thinking of the model it told, and how the session stands as it last
	// said (display.go)
	work     *work
	thought  string
	standing Standing
	// Runs once the follow ended, such as the start of the chat's next session (outgrown). nil for nothing
	after func()
}

// Follows the session of the chat when nothing follows it yet. Asked to hold, the agent takes the session up for it, which a message about
// to be sent wants. Otherwise only a session the agent holds already is followed
func (g *Gateway) followed(link *Link, r *route, hold bool) {
	agent, ok := g.agent()
	if !ok {
		return
	}
	r.mu.Lock()
	session, moved := r.Session, r.moved
	r.mu.Unlock()
	// A chat forgotten as its session moved to another profile follows it no more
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
	// A move that forgot the chat after the mark was read and looked for its follower before the follower was in place leaves it here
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
			link.Log().Warn().Str("session", session).Err(err).Msg("A chat's session could not be followed")
		}
		return
	}
	g.background(func() {
		for event := range events {
			g.heard(ctx, f, event)
		}
		cancel()
		// A session no more followed tells no reply ending
		f.route.mu.Lock()
		f.route.busy = false
		f.route.mu.Unlock()
		g.quiet(f)
		g.labour(link.ctx, f, WorkEnded)
		g.untask(link.ctx, f)
		g.untrail(link.ctx, f, false)
		g.unwork(link.ctx, f, false)
		g.readEnd(f, true)
		// A reply the chat watched grow is posted from the session's transcript once the chat is brought up to it
		g.unshow(link.ctx, f, true)
		g.mu.Lock()
		// A compression moves the chat on to another session, under whose id the chat is followed by then
		for id, following := range g.follows {
			if following == f {
				delete(g.follows, id)
			}
		}
		g.mu.Unlock()
		// What the session wrote that the listener missed, having fallen behind or been let go, is read from its transcript
		if link.ctx.Err() == nil {
			g.catchUp(link.ctx, link, r)
		}
		if f.after != nil {
			f.after()
		}
	})
}

// Follows the session of a chat of the profile in this icebath when nothing follows it yet, so what the agent asks there outside a reply,
// such as the questions an extension puts to the user, reaches the chat. false for a session no chat talks to here
func (g *Gateway) Attend(profile, session string) bool {
	link, r, ok := g.chatting(profile, session)
	if !ok {
		return false
	}
	g.followed(link, r, true)
	return true
}

// Stops following the session
func (g *Gateway) unfollowSession(session string) {
	g.mu.Lock()
	f := g.follows[session]
	delete(g.follows, session)
	g.mu.Unlock()
	if f != nil {
		f.cancel()
	}
}

// Stops following the sessions of the connection's chats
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

// One thing the session did, told to its chat. What lands in the chat, a message of the reply, a notice or a prompt, lands below the
// lines of tool progress shown so far, and the lines after it go below it
func (g *Gateway) heard(ctx context.Context, f *follow, event Event) {
	// How far the reply got comes with what it did. The thinking that came with the message is kept for the answer, and shows above the
	// message among the lines where the app asks so
	g.paced(f, event)
	if event.Reasoning != "" {
		g.thinks(ctx, f, event.Reasoning)
	}
	unshown := f.stream == nil || len(f.stream.ids) == 0
	switch {
	case event.Message != 0 && event.Interim && unshown && !f.link.shows(gatewayconfig.LeafInterim, true):
		// What the agent wrote on the way to its answer is left out where the app's setting says so, but for what the chat watched grow
		f.stream = nil
		g.passed(ctx, f, event.Message)
	case event.Message != 0:
		g.parted(ctx, f)
		// Where the chat is spoken to aloud, what is left of the message is read out
		g.readOut(ctx, f, event.Text, event.Interim)
		// A message the chat watched grow takes its last form in place, any other is posted. An answer with the model's thinking above it
		// and the line that says what answered below it, as the app's settings say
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
		// What is still read aloud of a reply that was stopped stops with it
		if event.Cut {
			g.readEnd(f, true)
		}
		// The message a reply that failed answered is marked so
		if event.Failed {
			g.failed(ctx, f.link, f.route)
		}
		// A reply that was stopped shows no more lines of tool progress, and the lines of one that failed are never taken away
		g.halted(f, event.Cut, event.Failed)
		// A warning of the agent is kept out of the chat where the app's setting says so
		if event.Warning && f.link.shows(gatewayconfig.LeafQuietWarnings, false) {
			break
		}
		g.parted(ctx, f)
		// A short notice, such as what a command did, goes once Notice lifetime passed
		if event.Short {
			g.brief(ctx, f.link, f.route, event.Notice)
		} else {
			g.tell(ctx, f.link, f.route, event.Notice)
		}
	case event.Taken != "":
		// What is still read aloud of a response a correction stopped stops with it, as the reply goes on from the correction
		if event.Taken == TakenRedirected {
			g.readEnd(f, true)
		}
		g.parted(ctx, f)
		g.acked(ctx, f, event.Taken, event.Tip)
	case event.Standing != nil:
		f.standing = *event.Standing
	case event.Busy:
		// A reply begins, whose tool calls show on a card and in lines of their own, and which may send again what an earlier one sent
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
		// The line that closes the reply is told where the app's setting shows it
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
	// The tool calls the event tells of show on the card of tasks of the reply under way, or as lines of tool progress where no card
	// takes their place, below the message they came with
	if len(event.Calls) > 0 {
		g.tasked(ctx, f, event.Calls)
		g.trailed(ctx, f, event.Calls)
		g.doing(ctx, f, event.Calls)
	}
}

// Tells the chat something its session's transcript does not hold, such as what a command did, as notice does for the user who last
// wrote there
func (g *Gateway) tell(ctx context.Context, link *Link, r *route, text string) {
	r.mu.Lock()
	user := r.User
	r.mu.Unlock()
	g.notice(ctx, link, r, text, user, false)
}

// Tells the chat a short notice, such as what a command did or why a reaction answers nothing, as tell does, taken back once Notice
// lifetime passed
func (g *Gateway) brief(ctx context.Context, link *Link, r *route, text string) {
	r.mu.Lock()
	user := r.User
	r.mu.Unlock()
	g.notice(ctx, link, r, text, user, true)
}

// Tells the chat something its session's transcript does not hold, after whatever is being posted there: to the user it concerns alone
// where the profile has notices go so. The answer to a command that came the way of the app that answers the one who wrote alone goes
// back that way. A short notice, as fades says, is taken back once Notice lifetime passed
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
		link.Log().Warn().Err(err).Msg("A session's reply was not sent to its chat")
		return
	}
	if fades {
		g.fade(link, chat, sent)
	}
}

// Takes a short notice back from the chat once Notice lifetime passed, on an app that takes messages back. One kept for good while the
// lifetime is zero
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
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A short notice could not be taken back")
			}
		}
	})
}

// Posts a notice that answers the user's message, such as why it was not let in or not handled: to them alone where it came the way of
// the app that answers the one who wrote alone, or where the profile has notices go to the user they concern. A short one, as fades
// says, such as the answer to a command, is taken back once Notice lifetime passed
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

// Who a notice in the chat is shown to alone: the user it concerns, in a chat of several people where the profile has notices go to the
// one they concern. Nobody where it is posted for everyone there
func privy(link *Link, chat Chat, person Person) Person {
	if person.ID == "" || cmp.Or(chat.Kind, Direct) == Direct ||
		link.Config.GetString(gatewayconfig.NoticeDelivery(link.Platform.Name)) != gatewayconfig.NoticePrivate {
		return Person{}
	}
	return person
}

// Where the chat is now
func (r *route) chat() Chat {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Chat
}

// Tells the chat the agent is writing, again every few seconds until the reply ends
func (g *Gateway) writing(ctx context.Context, f *follow) {
	conn, err := f.link.connection()
	// The app's writing sign may be off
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

// Ends the telling that the agent is writing
func (g *Gateway) quiet(f *follow) {
	if f.typing != nil {
		f.typing()
		f.typing = nil
	}
}

// Has the chat go on in the session a compression continued it in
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
		f.link.Log().Warn().Str("session", session).Err(err).Msg("A chat's session could not be kept")
	}
}

// What a chat is told, after the failure, of the new session it went on in
const (
	outgrownAgain   = "🔄 This chat goes on in a new session, which answers your last message again, and /resume goes back to the one before."
	outgrownCarried = "🔄 This chat goes on in a new session with the messages you sent since, and /resume goes back to the one before."
	outgrownNext    = "🔄 This chat goes on in a new session from your next message, and /resume goes back to the one before."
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

// Starts the chat over in a new session after a reply failed on a session that outgrew the model's context window. The hand-over waits for
// this follow to end, so the end of the old session's reply is told first. It runs on the connection's context, as this follow ends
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
			link.Log().Warn().Str("session", session).Err(err).Msg("A chat whose session outgrew the model's context window did not start over cleanly")
		}
		return
	}
	next, err := g.reopen(link.ctx, link, r, session)
	if next == "" {
		// What waits in the old session goes on there
		if _, err := agent.Outgrown(context.WithoutCancel(link.ctx), session, ""); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			link.Log().Debug().Str("session", session).Err(err).Msg("What waited in a session that outgrew the model's context window could not go on")
		}
	}
	if err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("A chat whose session outgrew the model's context window did not start over cleanly")
	}
	if next != "" {
		f.after = func() { g.outgrown(link, r, agent, session, next) }
	}
}

// reopen has the chat talk to a new session in place of from, and returns it, empty when the chat went on elsewhere meanwhile (renew)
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

// outgrown hands next what waited in from, once next has the chat's rules and the chat follows it, and tells the chat what next took. It
// runs whole while the connection closes, as what waited in from waits on it
func (g *Gateway) outgrown(link *Link, r *route, agent Agent, from, next string) {
	ctx := context.WithoutCancel(link.ctx)
	g.tune(ctx, link, r, agent)
	g.followed(link, r, true)
	grown, err := agent.Outgrown(ctx, from, next)
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", from).Err(err).Msg("A chat whose session outgrew the model's context window did not start over cleanly")
	}
	// The answer to the message sent again replies to it in the chat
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
		link.Log().Warn().Str("session", next).Err(err).Msg("A chat's session could not be kept")
	}
	link.Log().Info().Str("session", from).Str("next", next).Bool("again", grown.Again).Int("carried", grown.Carried).
		Msg("A chat started over in a new session because its session outgrew the model's context window")
	g.tell(ctx, link, r, outgrownNote(grown))
}

// Sends the chat a message its session wrote, once: one the chat was sent already is left out, and one the app could not take now is
// sent when the chat is next brought up to its session. An answer is owed to the chat from before its first send where the profile keeps
// answers as owed, and from then on the ledger sends it again, never the chat's catching up (obligations.go). What the agent wrote on the
// way to its answer makes no sound where the profile keeps the sounds for what matters, and a message that is the word for staying silent
// posts nothing where the chat may be left so. Above and below are what an answer is posted with beside its text, such as the model's
// thinking, which is never read aloud. A post that goes on where it stopped keeps those it began with. It returns false when the post
// failed and the chat is to be brought up to the message again, and true when the chat has the message or is never sent it from here
func (g *Gateway) deliver(ctx context.Context, link *Link, r *route, id int64, text string, interim bool, above, below string) bool {
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	if id <= r.Sent {
		r.mu.Unlock()
		return true
	}
	chat, asked, session := r.Chat, r.Asked, r.Session
	// A post that failed partway goes on where it stopped
	from := progress{Message: id}
	if r.Partly != nil && r.Partly.Message == id {
		from = *r.Partly
		above, below = cmp.Or(above, from.Above), cmp.Or(below, from.Below)
	}
	from.Above, from.Below = above, below
	r.mu.Unlock()
	// An answer cut off by the stop of the icebath that wrote it is sent by the boot sweep with its marker, never plainly from here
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
		// The files the reply names are had from the sandbox the session's commands run in, where they run in one, and an answer sends
		// those it names bare in its text too
		text = g.fetched(ctx, link.Config, session, text)
		if !interim {
			text = g.bare(ctx, link, r, session, text)
		}
		quiet := interim && link.Config.GetString(gatewayconfig.Notifications(link.Platform.Name)) == gatewayconfig.NotifyImportant
		// A chat that has the reply read aloud gets it as a voice message too
		// The voice message says the reply with every secret in it masked, as the text the chat is sent has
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
			// The answer is owed to the chat before its first send, and the chat counts as sent it from then on: a stop during the send
			// leaves it to the boot sweep, which sends it with a marker, rather than to the chat's catching up, which would send it plainly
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
					// The ledger sends the answer again, going on from where this post stopped
					r.Asked = ""
				}
				r.mu.Unlock()
				if owed == "" {
					link.late(r)
				}
				if err := g.save(ctx, link.Config, r); err != nil {
					link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("How far a reply reached its chat could not be kept")
				}
				if owed != "" {
					link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply did not reach its chat, and the ledger sends it again later")
					return true
				}
				link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply did not reach its chat and the rest of it is sent again later")
				return false
			}
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply was refused by the chat app for good")
		} else {
			// The other sessions of a chat of several people are shown what the bot said there
			shown, _ := g.media(link.Config, terminal.RedactChat(link.Config, text))
			g.posted(ctx, link, r, chat, sent.IDs, shown)
			// A reaction a user puts on the reply later is stored on the reply's row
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
	// The bot takes part in a thread it answered into, so what is written there next needs it named no more
	if chat.Thread != "" && chat.Kind != Direct {
		g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
	}
	r.mu.Lock()
	// Only the first message of a reply answers the user's
	r.Asked, r.behind, r.waited = "", time.Time{}, 0
	r.unpart(id)
	r.mu.Unlock()
	g.caughtUp(ctx, link, r, id)
	return true
}

// unpart lets go of the progress the route keeps of a post once the message reached the chat or was let go: the progress of that
// message, and that of an earlier one the chat goes on without. The progress of an answer the ledger sends again, which the chat counts
// as sent already, stays for that send. Called while r.mu is held
func (r *route) unpart(id int64) {
	if r.Partly != nil && (r.Partly.Message == id || r.Partly.Message > r.Sent) {
		r.Partly = nil
	}
}

// caughtUp counts the message of the session as sent to the chat, so the chat is never brought up to it again, and keeps that. Called
// while the chat's posting is held
func (g *Gateway) caughtUp(ctx context.Context, link *Link, r *route, id int64) {
	r.mu.Lock()
	if id > r.Sent {
		r.Sent = id
	}
	chat := r.Chat
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("How far a chat was sent could not be kept")
	}
}

// Has the chat brought up to its session again once a wait is over, as a send to it failed: each wait twice the one before, and no more
// than authority.ObligationMaxAttempts waits in a row. It reports whether a wait was set. Past them the chat waits for the next change of
// its session or the next connection, which bring it up again, so a chat the app keeps refusing is not tried for ever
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

// Brings the chat up to its session: every message the agent wrote there that the chat was not sent yet goes to it, oldest first
func (g *Gateway) catchUp(ctx context.Context, link *Link, r *route) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	r.mu.Lock()
	session, sent := r.Session, r.Sent
	r.mu.Unlock()
	// The chat goes on wherever a compression continued its session
	if tip, err := store.Tip(ctx, session); err == nil && tip != "" && tip != session {
		r.mu.Lock()
		r.Session, session = tip, tip
		r.mu.Unlock()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("session", tip).Err(err).Msg("A chat's session could not be kept")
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
		// What comes after a message whose post failed waits for it, so the chat has the messages in the order the session wrote them
		if !g.deliver(ctx, link, r, message.GetId(), message.GetText(), len(message.GetToolCalls()) > 0, "", "") {
			return
		}
	}
}

// Once the connection is made, reads the chats the profile has on the app, brings each up to its session and follows those the agent
// works in. Then does so again whenever the profile's sessions change, so what was written with no connection, or by another icebath,
// still reaches its chat. An answer that a reply cut off by the stop of icebath left at the end of a chat's session is kept as owed
// first, which the boot sweep of the connection sends with its marker (obligations.go)
func (g *Gateway) resume(link *Link) {
	routes, err := g.load(link.ctx, link)
	if err != nil {
		link.Log().Warn().Err(err).Msg("A chat app's chats could not be read")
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
		// A timer runs only while a chat is behind, set to the first one's wait. One still behind after its try waits firstBehind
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

// Brings the chats whose sessions changed up to them, every chat's when the store does not say which did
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
		// A session that ended in a compression goes on elsewhere, which the chat follows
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
