package relay

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of why this icebath stops the run of a delivery itself
const (
	lostWhy = "Another icebath took the message up, so this one stopped answering it."
	heldWhy = "The profile's folder is being moved, so the message waits until the move finishes."
)

// One delivery followed here, from its claim to its end: its run, whether the reply began, and why this icebath stopped it when it did
type follow struct {
	relay    *Relay
	delivery mail.Delivery
	// Closed once nothing more is done for the delivery here
	over chan struct{}
	// Closed once the reply began, once the run ended, and once icebath or the profile leaves the delivery
	begun, ended, leaving chan struct{}
	opened, closed, left  sync.Once
	mu                    sync.Mutex
	run                   *runner.Run
	began                 bool
	// Why this icebath stops the run, whether for the queue wait or for a stop asked of the delivery, whether the claim on it was lost, and
	// whether its run was asked to stop
	why          string
	busy, asked  bool
	lost, halted bool
}

func newFollow(r *Relay, d mail.Delivery) *follow {
	return &follow{relay: r, delivery: d, over: make(chan struct{}), begun: make(chan struct{}), ended: make(chan struct{}),
		leaving: make(chan struct{})}
}

// Origin of the run of the try of a delivery among the runs of its profile
func origin(id string, try int) string {
	return id + "/" + strconv.Itoa(try)
}

// Follows the delivery to its end: refused once it waited past its lifetime, before its queue wait is judged and before it is handed to a
// peer, carried to the icebath of a peer, settled from the record of a run an icebath that went away left, or answered here
func (f *follow) work(ctx context.Context) {
	defer close(f.over)
	d := f.delivery
	switch {
	case d.Stop != "" && d.Run == "":
		f.end(ctx, mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: d.Stop})
	case f.relay.stale(d, time.Now()):
		f.end(ctx, f.expiredEnd())
	case d.Peer != "":
		f.carry(ctx)
	case d.Run != "":
		f.recover(ctx)
	case d.Status == mail.Queued && !d.Until.IsZero() && !time.Now().Before(d.Until):
		f.end(ctx, f.busyEnd())
	default:
		f.answer(ctx)
	}
}

// Tells the run the reply began: called from what drives the run, so it returns at once
func (f *follow) watch(runner.Step) {
	f.opened.Do(func() {
		f.mu.Lock()
		f.began = true
		f.mu.Unlock()
		close(f.begun)
	})
}

// Told by the runner host that the run ended
func (f *follow) ran(*runner.Run) {
	f.closed.Do(func() { close(f.ended) })
}

// Leaves the delivery as icebath stops or its profile's folder moves: the runner host stops its run itself, and one carried to a peer or
// run by another icebath is let go of where it stands
func (f *follow) leave() {
	f.left.Do(func() { close(f.leaving) })
}

// Stops the run of the delivery, saying why, once. A run not there yet is stopped as soon as it is
func (f *follow) stop(why string, busy, asked bool) {
	f.mu.Lock()
	if f.why == "" {
		f.why, f.busy, f.asked = why, busy, asked
	}
	why = f.why
	run := f.run
	already := f.halted
	f.halted = f.halted || run != nil
	f.mu.Unlock()
	if run != nil && !already {
		f.relay.host.CancelOf(f.delivery.Target, Source, run.Origin, why)
	}
}

// Has the bot answer the delivery here: in the session it goes into, the Bot Session of its bot unless it is an answer going back to the
// session a message was sent from, as a run of the runner host, or as a note in that session. Then follows the run to its end and settles
// the delivery by what came of it
func (f *follow) answer(ctx context.Context) {
	r := f.relay
	d := f.delivery
	if d.Target != profile.Default && !r.config.Exists(d.Target) {
		f.end(ctx, refusal(mail.NoBot, fmt.Sprintf("There is no profile %s any more, so the message was not delivered.", d.Target)))
		return
	}
	if r.holding(d.Target, time.Now()) {
		f.requeue(ctx, false)
		return
	}
	session, err := f.session(ctx)
	if err != nil {
		if ctx.Err() != nil {
			f.requeue(ctx, false)
			return
		}
		f.end(ctx, refusal(mail.Unknown, "The message could not be given to its bot: "+strs.Full(err.Error())+" It is safe to send it again."))
		return
	}
	if d.Category == mail.Note {
		f.note(ctx, session)
		return
	}
	request := runner.Request{Profile: d.Target, Source: Source, Origin: origin(d.ID, d.Tries+1), Title: f.title(), Session: session,
		Text: d.Text, Author: f.author(), Watch: f.watch}
	guard := mail.ChainGuardOf(r.config.In(d.Target))
	f.handed(ctx, request.Author, guard)
	run, err := r.host.Dispatch(ctx, request, f.ran)
	if err != nil {
		f.returned(ctx, "", guard)
		if errors.Is(err, runner.ErrStopping) {
			f.requeue(ctx, false)
			return
		}
		f.end(ctx, refusal(mail.Unknown, "The message could not be given to its bot: "+strs.Full(err.Error())+" It is safe to send it again."))
		return
	}
	f.mu.Lock()
	f.run = run
	why := f.why
	f.mu.Unlock()
	if why != "" {
		f.stop(why, false, false)
	}
	launched, err := r.store.Launch(context.WithoutCancel(ctx), d.ID, r.process, session, run.ID)
	if err != nil {
		// Taken up elsewhere meanwhile, or the file of the bots could not be written: the run stops and whoever holds it settles it
		log.Warn().Str("delivery", d.ID).Err(err).Msg("The run answering a bot message could not be recorded, so it was stopped")
		f.mu.Lock()
		f.lost = true
		f.mu.Unlock()
		f.stop(lostWhy, false, false)
		if f.awaited(ctx) {
			f.returned(ctx, run.Reply.Turn, guard)
		}
		return
	}
	f.delivery = launched
	log.Info().Str("delivery", d.ID).Str("to", d.Target).Str("from", d.Author.Handle).Int("try", launched.Tries).Str("run", run.ID).
		Msg("A bot answers a message")
	if !f.follow(ctx) {
		// The relay or icebath stops while the run goes on: the claim is let go where it stands, and the icebath that takes the delivery
		// up next settles it from the record of the run
		f.free(ctx)
		return
	}
	f.returned(ctx, run.Reply.Turn, guard)
	f.conclude(ctx, run.Reply)
}

// Waits for the run of the delivery to end, while the relay and the runner host go on. Whether it ended
func (f *follow) awaited(ctx context.Context) bool {
	select {
	case <-f.ended:
		return true
	case <-ctx.Done():
	case <-f.relay.host.Context().Done():
	}
	select {
	case <-f.ended:
		return true
	default:
		return false
	}
}

// Who wrote what the run of the delivery answers, as its turn names it: a bot of this icebath as bot:<profile> and a bot of a peer as
// bot:<handle there> under the peer's name, each with the message of the exchange its chain counted. The answering bot for an answer. A
// bot of an icebath the profile does not know, which can't be messaged back, and a person of another icebath or a job by name alone. Zero
// for a person of this icebath, whose message reads as though typed in the Bot Session
func (f *follow) author() tools.Author {
	d := f.delivery
	id := ""
	switch {
	case d.Author.Kind == mail.FromBot && d.Author.Profile != "":
		id = tools.BotID(d.Author.Profile, "")
	case d.Author.Kind == mail.FromPeer && d.Author.Origin != "":
		id = tools.BotID(d.Author.Handle, d.Author.Origin)
	case d.Author.Kind == mail.FromPerson && d.Author.Profile != "":
		return tools.Author{}
	}
	bot := d.Author.Kind == mail.FromBot || d.Author.Kind == mail.FromPeer
	author, _ := tools.CleanAuthor(id, strs.Filled(d.Author.Name, d.Author.Handle), bot, d.Author.Hops, "")
	return author
}

// Tells the chain of the bot that the delivery hands it a turn: as a bot's message, as what came of a message the bot sent or of a run,
// or as a person's message, which ends the exchange
func (f *follow) handed(ctx context.Context, author tools.Author, guard mail.ChainGuard) {
	d := f.delivery
	start := mail.ChainStart{Kind: mail.FromPerson, Author: author, Quiet: strings.Contains(d.Message, roster.NoReply)}
	switch {
	case d.Category == mail.Answer || d.Category == mail.Result || d.Category == mail.Failure:
		start.Kind = mail.Answer
	case d.Author.Kind == mail.FromBot || d.Author.Kind == mail.FromPeer:
		start.Kind = mail.FromBot
	}
	if err := f.relay.store.Chains().Started(context.WithoutCancel(ctx), d.Target, start, guard); err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).Msg("The start of a bot's turn could not be counted in its exchange")
	}
}

// Tells the chain of the bot that the run of the turn the delivery handed it is over: turn is the id of the turn that ran, empty when
// none did
func (f *follow) returned(ctx context.Context, turn string, guard mail.ChainGuard) {
	d := f.delivery
	if err := f.relay.store.Chains().Ran(context.WithoutCancel(ctx), d.Target, turn, guard); err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).Msg("The end of a bot's turn could not be counted in its exchange")
	}
}

// Session the delivery goes into: the one it names, at its newest continuation, while it is a session of its profile. Otherwise the Bot
// Session of its bot, made when it has none
func (f *follow) session(ctx context.Context) (string, error) {
	r := f.relay
	d := f.delivery
	if d.Session != "" {
		store, err := r.host.Store(r.config.In(d.Target))
		if err != nil {
			return "", err
		}
		if found, err := store.Get(ctx, d.Session); err == nil && found.GetProfile() == d.Target {
			return store.Tip(ctx, found.GetId())
		}
	}
	chat, err := r.Chat(ctx, d.Target, true)
	if err != nil {
		return "", err
	}
	return chat.GetId(), nil
}

// Adds what came of a message to the session it was sent from, with no reply to it, and settles the delivery
func (f *follow) note(ctx context.Context, session string) {
	if err := f.relay.host.Note(ctx, session, f.delivery.Text); err != nil {
		if ctx.Err() != nil {
			f.requeue(ctx, false)
			return
		}
		f.end(ctx, mail.End{Status: mail.Failed, Reason: mail.Unknown, Error: "The note could not be added to the session: " +
			strs.Full(err.Error())})
		return
	}
	f.end(ctx, mail.End{Status: mail.Settled, Silent: true})
}

// What a user reads of the run of the delivery in the list of runs
func (f *follow) title() string {
	d := f.delivery
	name := strs.Filled(d.Author.Name, d.Author.Handle, "a bot")
	switch d.Category {
	case mail.Answer:
		return "Answer from " + name
	case mail.Result, mail.Failure:
		return name
	}
	if d.Author.Kind == mail.FromPerson {
		return "Your message"
	}
	return "Message from " + name
}

// Follows the run until it ended: the reply beginning noted, the claim renewed, a stop asked of the delivery passed on to its run, and the
// run stopped once its queue wait passed before its reply began. A claim lost stops the run and nothing more is written of it here. False
// when the relay or the runner host stopped before the run ended
func (f *follow) follow(ctx context.Context) bool {
	r := f.relay
	d := f.delivery
	renew := time.NewTimer(renewEvery)
	defer renew.Stop()
	var due <-chan time.Time
	if !d.Until.IsZero() {
		wait := time.NewTimer(time.Until(d.Until))
		defer wait.Stop()
		due = wait.C
	}
	begun := f.begun
	for {
		select {
		case <-f.ended:
			return true
		case <-ctx.Done():
			return f.awaited(ctx)
		case <-r.host.Context().Done():
			return f.awaited(ctx)
		case <-begun:
			// Once the reply began the queue wait no longer holds
			begun, due = nil, nil
			if _, err := r.store.Begin(context.WithoutCancel(ctx), d.ID, r.process); err != nil {
				log.Warn().Str("delivery", d.ID).Err(err).Msg("The start of a reply to a bot message could not be recorded")
			}
		case <-due:
			due = nil
			f.mu.Lock()
			began := f.began
			f.mu.Unlock()
			if !began {
				f.stop(f.busyWhy(), true, false)
			}
		case <-renew.C:
			renew.Reset(f.renew(ctx))
		}
	}
}

// Renews the claim on the delivery followed here: a claim lost stops its run, and a stop asked of the delivery is passed on to it. How
// long until the next renewal, sooner after one that failed
func (f *follow) renew(ctx context.Context) time.Duration {
	r := f.relay
	d := f.delivery
	found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process)
	switch {
	case err != nil:
		log.Warn().Str("delivery", d.ID).Err(err).Msg("The claim on a bot message could not be renewed")
		return renewRetry
	case !held:
		f.mu.Lock()
		f.lost = true
		f.mu.Unlock()
		f.stop(lostWhy, false, false)
	case found.Stop != "":
		f.stop(found.Stop, false, true)
	}
	return renewEvery
}

// Settles the delivery by what came of its run, or puts it back to wait for another. Nothing is written of one whose claim was lost
func (f *follow) conclude(ctx context.Context, reply runner.Reply) {
	f.mu.Lock()
	lost, began := f.lost, f.began
	f.mu.Unlock()
	if lost {
		return
	}
	ruled := f.judge(reply, began)
	if ruled.again {
		f.requeue(ctx, ruled.cut)
		return
	}
	f.end(ctx, ruled.end)
}

// Puts the delivery back to wait for its place, the claim let go, cut saying its icebath stopped under it before its reply began; the
// relay looks again at once
func (f *follow) requeue(ctx context.Context, cut bool) {
	if _, err := f.relay.store.Requeue(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process, cut); err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Err(err).Msg("A bot message could not be requeued")
	}
}

// Settles the delivery as the end says, with the answer that goes back to the bot that sent it, and tells a user who sent it
func (f *follow) end(ctx context.Context, end mail.End) {
	d := f.delivery
	end.Answer = f.answerOf(end)
	done, err := f.relay.store.Finish(context.WithoutCancel(ctx), d.ID, f.relay.process, end)
	if err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).
			Msg("A bot message's outcome could not be written. The next icebath to check it records the outcome")
		return
	}
	log.Info().Str("delivery", d.ID).Str("to", strs.Filled(d.Target, d.Peer+"/"+d.Bot)).Str("status", done.Status).Str("reason", done.Reason).
		Msg("A bot message finished")
	f.tell(done)
}
