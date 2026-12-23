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

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Cancellation reasons when icebath stops a delivery run internally
const (
	lostWhy   = "Another icebath process claimed the message, so this run stopped."
	heldWhy   = "The profile folder is being moved, so the message is waiting until the move finishes."
	pausedWhy = "The profile is paused, so the message waits until it is resumed."
)

// Tracks a single claimed delivery from start to completion.
type follow struct {
	relay    *Relay
	delivery mail.Delivery
	// Closed when work for this delivery finishes here
	over chan struct{}
	// Closed when the reply starts, when the run finishes, and when icebath stops following the delivery
	begun, ended, leaving chan struct{}
	opened, closed, left  sync.Once
	mu                    sync.Mutex
	run                   *runner.Run
	began                 bool
	// Stop reason, whether the stop was triggered by queue wait, user request, or a pause or folder move, whether the claim was lost, and whether the run was halted
	why               string
	busy, asked, held bool
	lost, halted      bool
}

func newFollow(r *Relay, d mail.Delivery) *follow {
	return &follow{relay: r, delivery: d, over: make(chan struct{}), begun: make(chan struct{}), ended: make(chan struct{}),
		leaving: make(chan struct{})}
}

// Returns the runner origin string for a specific delivery attempt.
func origin(id string, try int) string {
	return id + "/" + strconv.Itoa(try)
}

// Executes the delivery lifecycle: refuses expired or timed-out deliveries, forwards peer deliveries, recovers orphaned runs, or runs locally.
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
	case f.relay.paused(d.Target):
		f.requeue(ctx, false)
	case d.Status == mail.Queued && !d.Until.IsZero() && !time.Now().Before(d.Until):
		f.end(ctx, f.busyEnd())
	default:
		f.answer(ctx)
	}
}

// Marks the reply as started when the first runner step fires; called inline by the driver so it returns immediately.
func (f *follow) watch(runner.Step) {
	f.opened.Do(func() {
		f.mu.Lock()
		f.began = true
		f.mu.Unlock()
		close(f.begun)
	})
}

// Callback invoked by the runner host when the run finishes.
func (f *follow) ran(*runner.Run) {
	f.closed.Do(func() { close(f.ended) })
}

// Signals the follower to release the delivery during shutdown or profile relocation.
func (f *follow) leave() {
	f.left.Do(func() { close(f.leaving) })
}

// Cancels the delivery run with the given reason; if the run has not started yet, stores the reason to cancel at dispatch.
func (f *follow) stop(why string, busy, asked, held bool) {
	f.mu.Lock()
	if f.why == "" {
		f.why, f.busy, f.asked, f.held = why, busy, asked, held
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

// Dispatches the delivery locally into the target session (or appends a note), tracks the run, and records the final outcome.
func (f *follow) answer(ctx context.Context) {
	r := f.relay
	d := f.delivery
	if d.Target != profile.Default && !r.config.Exists(d.Target) {
		f.end(ctx, refusal(mail.NoBot, fmt.Sprintf("Profile %s no longer exists, so the message was not delivered.", d.Target)))
		return
	}
	if r.paused(d.Target) {
		f.requeue(ctx, false)
		return
	}
	select {
	case <-f.leaving:
		f.requeue(ctx, false)
		return
	default:
	}
	session, err := f.session(ctx)
	if err != nil {
		if ctx.Err() != nil {
			f.requeue(ctx, false)
			return
		}
		f.end(ctx, refusal(mail.Unknown, "Could not deliver the message to its bot: "+strs.Full(err.Error())+" It is safe to send it again."))
		return
	}
	if r.paused(d.Target) {
		f.requeue(ctx, false)
		return
	}
	select {
	case <-f.leaving:
		f.requeue(ctx, false)
		return
	default:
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
		f.end(ctx, refusal(mail.Unknown, "Could not deliver the message to its bot: "+strs.Full(err.Error())+" It is safe to send it again."))
		return
	}
	f.mu.Lock()
	f.run = run
	why := f.why
	f.mu.Unlock()
	if why != "" {
		f.stop(why, false, false, false)
	}
	launched, err := r.store.Launch(context.WithoutCancel(ctx), d.ID, r.process(), session, run.ID)
	if err != nil {
		// Another process claimed the delivery or the store write failed; stop this run so the claim holder resolves it
		log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record bot message run; stopping run")
		f.mu.Lock()
		f.lost = true
		f.mu.Unlock()
		f.stop(lostWhy, false, false, false)
		if f.awaited(ctx) {
			f.returned(ctx, run.Reply.Turn, guard)
		}
		return
	}
	f.delivery = launched
	log.Info().Str("delivery", d.ID).Str("to", d.Target).Str("from", d.Author.Handle).Int("try", launched.Tries).Str("run", run.ID).
		Msg("Bot is answering message")
	if !f.follow(ctx) {
		// Relay or icebath stopped mid-run; release the claim so another process can settle it from the run record
		f.free(ctx)
		return
	}
	f.returned(ctx, run.Reply.Turn, guard)
	f.conclude(ctx, run.Reply)
}

// Waits for the delivery run to end while ctx and the runner host remain active.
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

// Builds the tools.Author attribution for the run turn, returning the zero value for a local user so the prompt reads as direct input.
func (f *follow) author() tools.Author {
	d := f.delivery
	id := ""
	switch {
	case d.Author.Kind == mail.FromBot && d.Author.Profile != "":
		id = tools.BotID(d.Author.Profile, "")
	case d.Author.Kind == mail.FromPeer && d.Author.Via != "":
		id = tools.BotID(d.Author.Handle, d.Author.Via)
	case d.Author.Kind == mail.FromPeer && d.Author.Origin != "":
		id = tools.BotID(d.Author.Handle, d.Author.Origin)
	case d.Author.Kind == mail.FromPerson && d.Author.Profile != "":
		return tools.Author{}
	}
	bot := d.Author.Kind == mail.FromBot || d.Author.Kind == mail.FromPeer
	author, _ := tools.CleanAuthor(id, strs.Filled(d.Author.Name, d.Author.Handle), bot, d.Author.Hops, "")
	return author
}

// Records the start of a delivery turn in the bot's loop-guard chain.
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
		log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record turn start in exchange chain")
	}
}

// Records the completion of a delivery turn in the bot's loop-guard chain; turn is empty when no turn ran.
func (f *follow) returned(ctx context.Context, turn string, guard mail.ChainGuard) {
	d := f.delivery
	if err := f.relay.store.Chains().Ran(context.WithoutCancel(ctx), d.Target, turn, guard); err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record turn completion in exchange chain")
	}
}

// Returns the target session ID: the latest continuation of d.Session if it belongs to d.Target, otherwise the target's Bot Session.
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
	// Deliver where the Bot Session continues after compaction.
	if store, err := r.host.Store(r.config.In(d.Target)); err == nil {
		if tip, err := store.Tip(ctx, chat.GetId()); err == nil && tip != "" {
			return tip, nil
		}
	}
	return chat.GetId(), nil
}

// Appends a silent status note to the sending session and finishes the delivery.
func (f *follow) note(ctx context.Context, session string) {
	if err := f.relay.host.Note(ctx, session, f.delivery.Text); err != nil {
		if ctx.Err() != nil {
			f.requeue(ctx, false)
			return
		}
		f.end(ctx, mail.End{Status: mail.Failed, Reason: mail.Unknown, Error: "Could not add the note to the session: " +
			strs.Full(err.Error())})
		return
	}
	f.end(ctx, mail.End{Status: mail.Settled, Silent: true})
}

// Returns the display title shown for this delivery in the active runs list.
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

// Monitors the active run until completion, renewing the claim lease, recording reply start, and enforcing stop requests and queue wait limits.
// Returns false if ctx or the runner host shuts down before the run finishes.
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
		shifted := r.host.Shifted()
		if begun != nil && r.host.Held(d.Target) != "" {
			f.stop(pausedWhy, false, false, true)
		}
		select {
		case <-f.ended:
			return true
		case <-f.leaving:
			f.stop(heldWhy, false, false, true)
			select {
			case <-f.ended:
				return true
			default:
				return false
			}
		case <-ctx.Done():
			return f.awaited(ctx)
		case <-r.host.Context().Done():
			return f.awaited(ctx)
		case <-shifted:
		case <-begun:
			// Queue wait timeout no longer applies once the reply starts
			begun, due = nil, nil
			if _, err := r.store.Begin(context.WithoutCancel(ctx), d.ID, r.process()); err != nil {
				log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record reply start for bot message")
			}
		case <-due:
			due = nil
			f.mu.Lock()
			began := f.began
			f.mu.Unlock()
			if !began {
				switch {
				case r.host.Held(d.Target) != "":
					f.stop(pausedWhy, false, false, true)
				case r.paused(d.Target):
					f.stop(heldWhy, false, false, true)
				default:
					f.stop(f.busyWhy(), true, false, false)
				}
			}
		case <-renew.C:
			renew.Reset(f.renew(ctx))
		}
	}
}

// Renews the delivery claim lease, stopping the run if the claim was lost or a cancellation was requested.
// Returns the duration until the next renewal.
func (f *follow) renew(ctx context.Context) time.Duration {
	r := f.relay
	d := f.delivery
	found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process())
	switch {
	case err != nil:
		log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not renew claim on bot message")
		return renewRetry
	case !held:
		f.mu.Lock()
		f.lost = true
		f.mu.Unlock()
		f.stop(lostWhy, false, false, false)
	case found.Stop != "":
		f.stop(found.Stop, false, true, false)
	}
	return renewEvery
}

// Evaluates the run reply and either requeues or finishes the delivery, unless the claim was lost.
func (f *follow) conclude(ctx context.Context, reply runner.Reply) {
	f.mu.Lock()
	lost, began := f.lost, f.began
	f.mu.Unlock()
	if lost {
		return
	}
	ruled := f.reconsider(ctx, f.judge(reply, began), reply)
	if ruled.again {
		f.requeue(ctx, ruled.cut)
		return
	}
	f.end(ctx, ruled.end)
}

// reconsider refines a verdict with what the reply's transcript shows: a transient failure is not retried while the failed message is
// still the open tail of the session (the retry would merge into it), and a silent end after the bot wrote its answer elsewhere relays
// those last words.
func (f *follow) reconsider(ctx context.Context, ruled verdict, reply runner.Reply) verdict {
	f.mu.Lock()
	held := f.held
	f.mu.Unlock()
	if ruled.again && !ruled.cut && reply.Halt != runner.HaltPaused && !(reply.Halt == runner.HaltAsked && held) &&
		f.openTail(ctx, reply) {
		return verdict{end: mail.End{Status: mail.Failed, Reason: reason(reply), Error: strs.Full(reply.Failure)}}
	}
	if !ruled.again && ruled.end.Status == mail.Settled && ruled.end.Silent {
		if words := f.lastWords(ctx, reply); words != "" {
			ruled.end = mail.End{Status: mail.Settled, Reply: Forgotten + words}
		}
	}
	return ruled
}

// Releases the delivery back to the queue; cut indicates the process stopped before the reply began.
func (f *follow) requeue(ctx context.Context, cut bool) {
	if _, err := f.relay.store.Requeue(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process(), cut); err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Err(err).Msg("Could not requeue bot message")
	}
}

// Records the final delivery outcome, queues any return answer, and notifies a human sender.
func (f *follow) end(ctx context.Context, end mail.End) {
	d := f.delivery
	end.Answer = f.answerOf(end)
	done, err := f.relay.store.Finish(context.WithoutCancel(ctx), d.ID, f.relay.process(), end)
	if err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).
			Msg("Could not write bot message outcome; next process will resolve it")
		return
	}
	log.Info().Str("delivery", d.ID).Str("to", strs.Filled(d.Target, d.Peer+"/"+d.Bot)).Str("status", done.Status).Str("reason", done.Reason).
		Msg("Finished bot message")
	f.tell(done)
}
