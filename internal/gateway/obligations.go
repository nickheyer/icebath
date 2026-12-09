package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	processes "github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The answers owed to chats, which the store keeps as delivery obligations (sessions.Deliveries). An answer is recorded before its first
// send and marked once the chat app took it or refused it. From its record on, the ledger and not the transcript cursor sends it again:
// at once when its connection comes back, after a short wait or the wait the rate limit of the chat app asked for while icebath runs,
// and once more after icebath starts again. A sweep abandons an answer that used up its sends or is a day old, and an answer sent again
// starts with a marker, because the chat may have it already.

// reconnectOnly is the failure an answer keeps when its send never reached the chat app because the connection was gone: only a
// reconnect sends it again, at once
const reconnectOnly = "send_path_degraded"

// refusedPrefix starts the failure of a send the chat app refused for good, such as to a chat that is gone or by a bot its user blocked:
// no timer and no reconnect sends it again, and only the sweep after icebath starts again tries it once more
const refusedPrefix = "refused:"

// retryBackoff holds the waits before a failed answer of this process goes out again while icebath runs, by the sends a sweep already
// spent on it. The last send it may spend is left to the sweep after icebath starts again, so an outage longer than the waits never
// loses it for good
var retryBackoff = [authority.ObligationMaxAttempts - 1]time.Duration{30 * time.Second, 2 * time.Minute}

// The longest a retry timer sleeps for one deadline, so a long or wrong wait never holds it for hours, and the slack it adds so it wakes
// after the deadline rather than on it. The deadline of each answer, not the timer, decides whether it is due
const (
	retrySleepMost = 15 * time.Minute
	retrySlack     = 2 * time.Second
)

// obligationID returns the id of an answer owed to a chat: the first 24 hex digits of the SHA-256 of the chat key of its session, the
// reference of its message and its text. The same message with the same text has the same id, so recording it again starts it over, and
// two chats never share one
func obligationID(key, ref, text string) string {
	sum := sha256.Sum256([]byte(key + "|" + ref + "|" + text))
	return hex.EncodeToString(sum[:])[:24]
}

// obligationRef returns the reference of a transcript message in the id of the answer it holds: its row in the transcript
func obligationRef(row int64) string {
	return strconv.FormatInt(row, 10)
}

// sendFailure returns the failure an answer keeps for the error of its send: refusedPrefix and the error for a send the chat app refused
// for good, the wait for a refusal by the rate limit of the chat app as authority.FloodFailure writes it, reconnectOnly for a send that
// found no connection, and the error itself for any other
func sendFailure(err error) string {
	var refused *Refusal
	if errors.As(err, &refused) {
		return refusedPrefix + " " + strings.TrimSpace(err.Error())
	}
	if later, waits := errors.AsType[*Later](err); waits {
		return authority.FloodFailure(max(time.Until(later.Until), time.Second))
	}
	if errors.Is(err, ErrOffline) {
		return reconnectOnly
	}
	return cmp.Or(strings.TrimSpace(err.Error()), "The chat app did not take the reply.")
}

// reconnectFailure reports whether only a reconnect sends the answer again: its send found no connection
func reconnectFailure(failure string) bool {
	return strings.ToLower(strings.TrimSpace(failure)) == reconnectOnly
}

// refusedFailure reports whether the chat app refused the send of the answer for good
func refusedFailure(failure string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(failure)), refusedPrefix)
}

// retryAt returns the earliest time a failed answer of this process may go out again while icebath runs, and false for one that the
// timers and the reconnect sweep leave alone. A refusal by the rate limit waits what the chat app asked from the time of the refusal, an
// answer whose send found no connection is due at once, one the chat app refused for good is never due, and any other waits retryBackoff
// by the sends spent on it, never spending the last one
func retryAt(updated time.Time, failure string, attempts int) (time.Time, bool) {
	switch {
	case authority.IsFlood(failure):
		return authority.FloodNotBefore(updated, failure), true
	case reconnectFailure(failure):
		return updated, true
	case refusedFailure(failure), attempts >= len(retryBackoff):
		return time.Time{}, false
	}
	return updated.Add(retryBackoff[max(attempts, 0)]), true
}

// retrySleep returns how long a retry timer sleeps for a deadline the wait away: never less than nothing nor more than retrySleepMost,
// and retrySlack on top
func retrySleep(wait time.Duration) time.Duration {
	return min(max(wait, 0), retrySleepMost) + retrySlack
}

// nextRetry returns the earliest time one of the failed answers of this process on the chat app and profile may go out again, and false
// when none waits for a timer. An answer that only a reconnect sends, one that is never due, one that used up its sends and one recorded
// more than authority.ObligationStaleAfter before now are left to the sweeps, which abandon the last two
func nextRetry(rows []authority.FailedObligation, platform, profile string, now time.Time) (time.Time, bool) {
	profile = authority.ObligationProfile(profile)
	var next time.Time
	found := false
	for _, row := range rows {
		if row.Platform != platform || authority.ObligationProfile(row.Profile) != profile || reconnectFailure(row.LastError) {
			continue
		}
		due, ok := retryAt(row.Updated, row.LastError, row.Attempts)
		if !ok || row.Attempts >= authority.ObligationMaxAttempts || now.Sub(row.Created) > authority.ObligationStaleAfter {
			continue
		}
		if !found || due.Before(next) {
			next, found = due, true
		}
	}
	return next, found
}

// deliveries returns the delivery obligations of the store of the connection's profile, false when the store can't be had
func (g *Gateway) deliveries(link *Link) (sessions.Deliveries, bool) {
	store, err := g.store(link.Config)
	if err != nil {
		return nil, false
	}
	return store.Deliveries(), true
}

// ledger returns the delivery obligations of the connection's profile, false when the profile keeps no answers as owed or its store
// can't be had
func (g *Gateway) ledger(link *Link) (sessions.Deliveries, bool) {
	if !link.Config.GetBool(gatewayconfig.DeliveryLedger) {
		return nil, false
	}
	return g.deliveries(link)
}

// owe records the answer at the row of the session's transcript as owed to the chat before its first send, marks it attempting, and
// returns its id: text is the answer as the transcript holds it, which names it, and content what the chat is sent. Empty when the
// profile keeps no answers as owed, or when the record failed, which is logged, and the answer then goes as any message does
func (g *Gateway) owe(ctx context.Context, link *Link, r *route, chat Chat, row int64, text, content string) string {
	deliveries, ok := g.ledger(link)
	if !ok {
		return ""
	}
	r.mu.Lock()
	key := r.Key
	r.mu.Unlock()
	ctx = context.WithoutCancel(ctx)
	obligation := authority.Obligation{ID: obligationID(key, obligationRef(row), text), SessionKey: key, Platform: link.Platform.Name,
		Chat: chat.ID, Thread: chat.Thread, Content: content, Profile: link.Profile()}
	if err := deliveries.Record(ctx, obligation); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply was not kept as owed to its chat, so no ledger sends it again")
		return ""
	}
	if err := deliveries.MarkAttempting(ctx, obligation.ID); err != nil {
		link.Log().Debug().Str("obligation", obligation.ID).Err(err).Msg("A reply owed to a chat was not marked as being sent")
	}
	return obligation.ID
}

// paid marks the answer owed under the id as its send left it: delivered when the chat app took it, and otherwise failed with
// sendFailure of the error. A failure that waits for a time has the connection's retry timer read its deadlines again. One that waits for
// a reconnect has a connection made again meanwhile sweep once more, as that connection's sweep may have run before this failure was
// kept. Nothing happens for an empty id
func (g *Gateway) paid(ctx context.Context, link *Link, id string, err error) {
	if id == "" {
		return
	}
	deliveries, ok := g.deliveries(link)
	if !ok {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err == nil {
		if err := deliveries.MarkDelivered(ctx, id); err != nil {
			link.Log().Debug().Str("obligation", id).Err(err).Msg("A reply that reached its chat was not marked as delivered")
		}
		return
	}
	failure := sendFailure(err)
	if err := deliveries.MarkFailed(ctx, id, failure); err != nil {
		link.Log().Warn().Str("obligation", id).Err(err).Msg("A reply that did not reach its chat was not marked as failed")
		return
	}
	switch {
	case refusedFailure(failure):
	case reconnectFailure(failure):
		if live, ok := g.linked(link.Profile(), link.Platform.Name); ok && live != link {
			if _, err := live.connection(); err == nil {
				g.background(func() { g.retry(live.ctx, live) })
			}
		}
	default:
		g.rearm(link)
	}
}

// rearm has the connection's retry timer read the deadlines of its failed answers again, and starts the timer when none runs. The timer
// sleeps until the earliest is due, has the runtime sweep send what is due, and ends once no answer waits for it or the connection ends
func (g *Gateway) rearm(link *Link) {
	link.mu.Lock()
	if link.retrying != nil {
		select {
		case link.retrying <- struct{}{}:
		default:
		}
		link.mu.Unlock()
		return
	}
	wake := make(chan struct{}, 1)
	link.retrying = wake
	link.mu.Unlock()
	g.background(func() { g.retrier(link, wake) })
}

// retrier is the connection's retry timer, woken by rearm
func (g *Gateway) retrier(link *Link, wake chan struct{}) {
	ctx := link.ctx
	defer func() {
		link.mu.Lock()
		if link.retrying == wake {
			link.retrying = nil
		}
		link.mu.Unlock()
	}()
	for ctx.Err() == nil {
		// A connection that went sends nothing, and the connection made again in its place sweeps and arms a timer of its own
		if _, err := link.connection(); err != nil {
			return
		}
		// A wake that came before this read is answered by it, as the failure that sent it was kept before
		select {
		case <-wake:
		default:
		}
		due, ok := g.nextDue(ctx, link)
		if !ok {
			// The timer ends unless a wake came after the read, which rearm sends while it holds the lock
			link.mu.Lock()
			woken := len(wake) > 0
			if !woken {
				link.retrying = nil
			}
			link.mu.Unlock()
			if woken {
				continue
			}
			return
		}
		timer := time.NewTimer(retrySleep(time.Until(due)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			// A failure kept since may be due sooner
			timer.Stop()
			continue
		case <-timer.C:
		}
		g.retry(ctx, link)
	}
}

// nextDue returns when the earliest failed answer of this process on the connection is due, and false when none waits for the timer. A
// store that can't be read is asked again after retrySleepMost
func (g *Gateway) nextDue(ctx context.Context, link *Link) (time.Time, bool) {
	deliveries, ok := g.ledger(link)
	if !ok {
		return time.Time{}, false
	}
	rows, err := deliveries.Failed(ctx)
	if err != nil {
		if ctx.Err() == nil {
			link.Log().Warn().Err(err).Msg("The replies a chat app is owed could not be read, so they are read again later")
		}
		return time.Now().Add(retrySleepMost), true
	}
	return nextRetry(rows, link.Platform.Name, link.Profile(), time.Now())
}

// retry is the runtime sweep of the connection: the failed answers of this process on it, each due by retryAt, are claimed and sent again
// with their marker. A sweep abandons the ones that used up their sends or are a day old. A connection that is not up claims nothing
func (g *Gateway) retry(ctx context.Context, link *Link) {
	deliveries, ok := g.ledger(link)
	if !ok {
		return
	}
	if _, err := link.connection(); err != nil {
		return
	}
	candidates, err := deliveries.RetryCandidates(ctx, link.Platform.Name, link.Profile())
	if err != nil {
		link.Log().Warn().Err(err).Msg("The replies a chat app is owed could not be read")
		return
	}
	var due []authority.RetryDue
	for _, candidate := range candidates {
		if at, ok := retryAt(candidate.Updated, candidate.LastError, candidate.Attempts); ok {
			due = append(due, authority.RetryDue{RetryCandidate: candidate, NotBefore: at})
		}
	}
	claims, err := deliveries.Retry(ctx, link.Platform.Name, link.Profile(), time.Time{}, due)
	if err != nil {
		link.Log().Warn().Err(err).Msg("The replies a chat app is owed could not be taken up again")
		return
	}
	for _, claim := range claims {
		g.redeliver(ctx, link, claim)
	}
}

// reclaim takes up, as the connection comes up, the answers owed on it and on the connections that other profiles answer chats through
// it with
func (g *Gateway) reclaim(link *Link) {
	for _, target := range append([]*Link{link}, g.lends(link)...) {
		g.swept(target)
	}
}

// swept takes up the answers owed on the connection as it comes up. The boot sweep claims those of the processes that stopped, the
// connection's own pending, attempting and failed ones, and sends each again after the marker it needs, or keeps one that a rate limit
// refused until its wait is over. Then the runtime sweep sends this process's failed answers that are due, as after any reconnect, and
// the retry timer takes what still waits
func (g *Gateway) swept(link *Link) {
	deliveries, ok := g.ledger(link)
	if !ok {
		return
	}
	ctx := link.ctx
	owners, err := deliveries.Owners(ctx)
	if err != nil {
		link.Log().Warn().Err(err).Msg("The processes that owe chats replies could not be read")
	}
	// Each owner is judged between the read and the sweep: a process that runs keeps its answers, and an answer no process owns counts
	// as one of a process that stopped without being listed
	var dead []string
	for _, owner := range owners {
		if owner != "" && !processes.Live(link.Config.Dir(), owner) {
			dead = append(dead, owner)
		}
	}
	claims, err := deliveries.Recover(ctx, sessions.DeliverySweep{Dead: dead, Platforms: []string{link.Platform.Name},
		Targets: []sessions.DeliveryTarget{{Platform: link.Platform.Name, Profile: link.Profile()}}})
	switch {
	case errors.Is(err, sessions.ErrNoProcess):
		link.Log().Debug().Msg("Replies owed by stopped processes are left to a process that has a key")
	case err != nil:
		link.Log().Warn().Err(err).Msg("The replies owed by stopped processes could not be taken up")
	}
	for _, claim := range claims {
		// An answer a rate limit refused stays failed until its wait is over, which the retry timer below waits for
		if !claim.Adopted {
			g.redeliver(ctx, link, claim)
		}
	}
	g.retry(ctx, link)
	g.rearm(link)
}

// redeliver sends again an answer a sweep claimed, in its chat, after the marker it needs, and marks it as the send left it. The marker
// is the one the claim names, and authority.ObligationRestartMarker for a claim that needs one and names none. An answer whose post the
// chat's route stopped partway goes on from where it stopped, its marker alone ahead of what is left. A claim whose send never starts,
// as the connection went or the work ends, goes back to waiting with its send refunded: an answer a rate limit refused keeps its wait,
// and any other waits for the next reconnect
func (g *Gateway) redeliver(ctx context.Context, link *Link, claim authority.ClaimedObligation) {
	deliveries, ok := g.deliveries(link)
	if !ok {
		return
	}
	if _, err := link.connection(); err != nil || ctx.Err() != nil {
		g.unclaim(ctx, link, deliveries, claim)
		return
	}
	r, row := g.owing(ctx, link, claim)
	chat := Chat{ID: claim.Chat, Thread: claim.Thread}
	from := progress{Message: row}
	if r != nil {
		r.posting.Lock()
		defer r.posting.Unlock()
		r.mu.Lock()
		if r.Chat.ID == claim.Chat {
			chat = r.Chat
			chat.Thread = claim.Thread
		}
		if row != 0 && r.Partly != nil && r.Partly.Message == row {
			from = *r.Partly
		}
		r.mu.Unlock()
	}
	marker := ""
	if claim.NeedsMarker {
		marker = cmp.Or(claim.Marker, authority.ObligationRestartMarker)
	}
	markdown := marker + claim.Content
	var err error
	var sent, told Sent
	made := from
	if from.Voice > 0 || from.Parts > 0 || from.Files > 0 || from.Singles > 0 || from.Rich {
		// What reached the chat before stays as it is, so the marker goes in a message of its own ahead of the rest
		markdown = claim.Content
		if marker != "" {
			told, _, err = g.posts(ctx, link, chat, strings.TrimSpace(marker), sending{role: Answer})
		}
	}
	if err == nil {
		sent, made, err = g.posts(ctx, link, chat, markdown, sending{role: Answer, from: from})
	}
	// A send that found no connection, or that the end of the work stopped, before anything of it reached the chat never started
	untouched := len(told.IDs) == 0 && len(sent.IDs) == 0 && made.Voice == from.Voice && made.Parts == from.Parts &&
		made.Files == from.Files && made.Singles == from.Singles && made.Rich == from.Rich
	if err != nil && untouched && (errors.Is(err, ErrOffline) || ctx.Err() != nil) {
		g.unclaim(ctx, link, deliveries, claim)
		return
	}
	g.paid(ctx, link, claim.ID, err)
	if r == nil {
		return
	}
	var refused *Refusal
	r.mu.Lock()
	switch {
	case err == nil:
		if row != 0 && r.Partly != nil && r.Partly.Message == row {
			r.Partly = nil
		}
		// A reaction a user puts on the reply later is stored on the reply's row
		if row != 0 {
			for _, posted := range sent.IDs {
				if posted != "" {
					r.Replied = append(r.Replied, replyPost{ID: posted, Message: row})
				}
			}
			if over := len(r.Replied) - takenKept; over > 0 {
				r.Replied = r.Replied[over:]
			}
		}
	case errors.As(err, &refused):
		if row != 0 && r.Partly != nil && r.Partly.Message == row {
			r.Partly = nil
		}
	case row != 0:
		// The next send of it goes on from where this one stopped
		r.Partly = &made
	}
	r.mu.Unlock()
	if err == nil {
		link.Log().Info().Str("chat", chat.ID).Str("obligation", claim.ID).Int("attempt", claim.Attempts).
			Msg("A reply owed to a chat was sent again")
		// The other sessions of a chat of several people are shown what the bot said there
		shown, _ := g.media(link.Config, claim.Content)
		g.posted(ctx, link, r, chat, sent.IDs, shown)
		if chat.Thread != "" && chat.Kind != Direct {
			g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
		}
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("How far a reply owed to a chat was sent could not be kept")
	}
}

// unclaim gives back a claim whose send never started, with its send refunded: an answer a rate limit refused keeps its error, so it
// waits the wait once more, and any other waits for the next reconnect
func (g *Gateway) unclaim(ctx context.Context, link *Link, deliveries sessions.Deliveries, claim authority.ClaimedObligation) {
	failure := reconnectOnly
	if authority.IsFlood(claim.LastError) {
		failure = claim.LastError
	}
	if _, err := deliveries.ReleaseRuntimeClaim(context.WithoutCancel(ctx), claim.ID, failure); err != nil {
		link.Log().Warn().Str("obligation", claim.ID).Err(err).Msg("A reply owed to a chat that was not sent could not be given back")
	}
}

// owing returns the connection's chat that a claimed answer is owed to and the row of the chat's transcript that holds it: nil when no
// chat of the connection has the answer's key, and zero when the transcript of its session no longer holds the answer
func (g *Gateway) owing(ctx context.Context, link *Link, claim authority.ClaimedObligation) (*route, int64) {
	g.mu.Lock()
	r := g.routes[claim.SessionKey]
	g.mu.Unlock()
	if r == nil || r.Profile != link.Profile() || r.Platform != link.Platform.Name {
		return nil, 0
	}
	store, err := g.store(link.Config)
	if err != nil {
		return r, 0
	}
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return r, 0
	}
	for _, message := range slices.Backward(messages) {
		if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT &&
			obligationID(claim.SessionKey, obligationRef(message.GetId()), message.GetText()) == claim.ID {
			return r, message.GetId()
		}
	}
	return r, 0
}

// crashLeft settles, as a chat comes back after icebath started again, the turn of its session that the stop cut off after the turn
// wrote its answer, so that turn never runs again: it ended with that answer and lost only its settlement. Where the profile keeps
// answers as owed and the chat was never sent the answer, the answer is kept as owed first. That reply may show in the chat already, as
// it grew there before the stop, so the boot sweep of the connection sends the answer once with authority.ObligationRestartMarker, and
// the transcript cursor never sends it plainly. A turn cut off before it wrote its answer is left as it is, to be picked up again. It
// returns the row of the answer kept as owed, and zero when there is none
func (g *Gateway) crashLeft(ctx context.Context, link *Link, r *route) int64 {
	r.mu.Lock()
	key, session, sent, chat, cut := r.Key, r.Session, r.Sent, r.Chat, !r.ResumePending.IsZero()
	r.mu.Unlock()
	if !cut {
		return 0
	}
	store, err := g.store(link.Config)
	if err != nil {
		return 0
	}
	turn, ok := cutTurnOf(ctx, store, session)
	if !ok {
		return 0
	}
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return 0
	}
	// The last message the transcript shows decides: a reply that went on after its answer, or never wrote one, owes no answer, and nor
	// does an answer written before the cut turn last started, which the transcript cursor sends as it sends any message
	var last *sessionsv1.Message
	for _, message := range slices.Backward(messages) {
		if !message.GetRemoved() && message.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			last = message
			break
		}
	}
	if last == nil || last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || len(last.GetToolCalls()) > 0 || last.GetTime() == nil ||
		last.GetTime().AsTime().Before(turn.Started) {
		return 0
	}
	kept := int64(0)
	text := r.voiced(last.GetText(), false)
	if deliveries, ok := g.ledger(link); ok && last.GetId() > sent && strings.TrimSpace(text) != "" {
		content := g.bare(ctx, link, r, session, g.fetched(ctx, link.Config, session, text))
		obligation := authority.Obligation{ID: obligationID(key, obligationRef(last.GetId()), last.GetText()), SessionKey: key,
			Platform: link.Platform.Name, Chat: chat.ID, Thread: chat.Thread, Content: content, Profile: link.Profile()}
		// An answer kept as owed at or after the time it was written was recorded before its send, which the sweep takes up as it is
		if err := deliveries.RecordCrashLeft(context.WithoutCancel(ctx), obligation, last.GetTime().AsTime()); err != nil {
			// The turn stays cut off, so it is picked up again rather than lose its answer
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply cut off by the stop was not kept as owed to its chat")
			return 0
		}
		link.mu.Lock()
		if link.crashed == nil {
			link.crashed = map[string]int64{}
		}
		link.crashed[key] = last.GetId()
		link.mu.Unlock()
		kept = last.GetId()
	}
	// Without the ledger, or once the chat has the answer, the transcript cursor is what sends it, and an answer that is the word for
	// staying silent where the chat may be left so is sent nowhere
	settleCut(ctx, link, store, turn)
	return kept
}

// ledgerInstance names this run of the process to a reader of the epochs when the chat apps begin its epoch
const ledgerInstance = "gateway"

// liveEpoch returns the live epoch of this process on the store, and begins one when the process has none. The begin takes over the
// work of the processes that stopped, so a turn one of them left started reads as cut off from then on
func liveEpoch(ctx context.Context, store sessions.Store) (authority.Epoch, error) {
	epochs := store.Epochs()
	epoch, live, err := epochs.CurrentEpoch(ctx)
	if err != nil || live {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, ledgerInstance)
}

// cutTurnOf returns the newest turn of the session that a stop cut off after it started, unknown in the admission ledger, once the
// epoch of this process began. false when the session has no such turn or the ledger can't be read
func cutTurnOf(ctx context.Context, store sessions.Store, session string) (authority.Admission, bool) {
	if _, err := liveEpoch(ctx, store); err != nil {
		return authority.Admission{}, false
	}
	rows, err := store.Ledger().List(ctx, session, true)
	if err != nil {
		return authority.Admission{}, false
	}
	for _, row := range slices.Backward(rows) {
		if row.Status == authority.AdmissionUnknown && row.Attempts > 0 {
			return row, true
		}
	}
	return authority.Admission{}, false
}

// settleCut ends for good the cut-off turn whose answer the transcript holds, so the agent never runs it again, under the live epoch of
// this process, and once more under the next epoch when another begin of this process retired that one meanwhile. A turn that a pick-up
// took up meanwhile stays as the pick-up left it
func settleCut(ctx context.Context, link *Link, store sessions.Store, turn authority.Admission) {
	ctx = context.WithoutCancel(ctx)
	var err error
	for range 2 {
		var epoch authority.Epoch
		if epoch, err = liveEpoch(ctx, store); err != nil {
			break
		}
		if _, err = store.Ledger().ResolveUnknown(ctx, epoch, turn.ID, turn.Generation, "", nil); !errors.Is(err, fault.ErrStaleEpoch) {
			break
		}
	}
	if err != nil {
		link.Log().Warn().Str("session", turn.Session).Err(err).Msg("A reply cut off by the stop after it wrote its answer was not settled")
	}
}

// crashedAt returns the row of the answer of the route that crashLeft kept as owed on the connection, zero for none
func (l *Link) crashedAt(r *route) int64 {
	r.mu.Lock()
	key := r.Key
	r.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.crashed[key]
}
