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

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Delivery obligations track pending chat replies in the store so failed or interrupted sends retry across reconnects and restarts.
// Recorded before the first send attempt and retried with a restart marker when redelivering.

// reconnectOnly marks obligations that failed to send without an open connection and are retried immediately on reconnect.
const reconnectOnly = "send_path_degraded"

// refusedPrefix marks permanent platform rejections, which runtime timers skip and startup recovery retries once.
const refusedPrefix = "refused:"

// retryBackoff defines delays between in-process retries, reserving the final attempt for startup recovery.
var retryBackoff = [authority.ObligationMaxAttempts - 1]time.Duration{30 * time.Second, 2 * time.Minute}

// retrySleepMost caps single timer sleeps, and retrySlack wakes timers slightly after deadlines.
const (
	retrySleepMost = 15 * time.Minute
	retrySlack     = 2 * time.Second
)

// obligationID derives a stable 24-hex-char ID from the route key, transcript row reference, and reply text.
func obligationID(key, ref, text string) string {
	sum := sha256.Sum256([]byte(key + "|" + ref + "|" + text))
	return hex.EncodeToString(sum[:])[:24]
}

// obligationRef formats a transcript message row ID for obligationID.
func obligationRef(row int64) string {
	return strconv.FormatInt(row, 10)
}

// sendFailure classifies a send error into an obligation failure string.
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
	return cmp.Or(strings.TrimSpace(err.Error()), "Chat app failed to accept reply.")
}

// reconnectFailure reports whether failure indicates a disconnected send path.
func reconnectFailure(failure string) bool {
	return strings.ToLower(strings.TrimSpace(failure)) == reconnectOnly
}

// refusedFailure reports whether failure is a permanent platform rejection.
func refusedFailure(failure string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(failure)), refusedPrefix)
}

// retryAt computes the earliest retry timestamp for a failed obligation, or false if left to startup or reconnect recovery.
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

// retrySleep clamps a retry wait duration to [0, retrySleepMost] plus retrySlack.
func retrySleep(wait time.Duration) time.Duration {
	return min(max(wait, 0), retrySleepMost) + retrySlack
}

// nextRetry returns the earliest scheduled in-process retry time for platform and profile, or false if none.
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

// deliveries returns the delivery obligation store for link's profile.
func (g *Gateway) deliveries(link *Link) (sessions.Deliveries, bool) {
	store, err := g.store(link.Config)
	if err != nil {
		return nil, false
	}
	return store.Deliveries(), true
}

// ledger returns the delivery obligation store if DeliveryLedger is enabled for link.
func (g *Gateway) ledger(link *Link) (sessions.Deliveries, bool) {
	if !link.Config.GetBool(gatewayconfig.DeliveryLedger) {
		return nil, false
	}
	return g.deliveries(link)
}

// owe records an outgoing reply as a pending delivery obligation and marks it attempting before the first send.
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
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not record delivery obligation, ledger retry disabled")
		return ""
	}
	if err := deliveries.MarkAttempting(ctx, obligation.ID); err != nil {
		link.Log().Debug().Str("obligation", obligation.ID).Err(err).Msg("Could not mark delivery obligation as attempting")
	}
	return obligation.ID
}

// paid updates a recorded delivery obligation as delivered or failed and schedules retries as needed.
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
			link.Log().Debug().Str("obligation", id).Err(err).Msg("Could not mark delivery obligation as delivered")
		}
		return
	}
	failure := sendFailure(err)
	if err := deliveries.MarkFailed(ctx, id, failure); err != nil {
		link.Log().Warn().Str("obligation", id).Err(err).Msg("Could not mark delivery obligation as failed")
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

// rearm wakes or starts the per-link retry timer goroutine.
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

// retrier runs the per-link retry timer loop until the link disconnects or no pending retries remain.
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
		// Exit when disconnected because a new connection runs its own recovery sweep and timer.
		if _, err := link.connection(); err != nil {
			return
		}
		// Drain pending wake signals before reading deadlines.
		select {
		case <-wake:
		default:
		}
		due, ok := g.nextDue(ctx, link)
		if !ok {
			// Exit unless rearm queued another wake signal under the lock.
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
			// Recompute earliest deadline when a new failure arrives.
			timer.Stop()
			continue
		case <-timer.C:
		}
		g.retry(ctx, link)
	}
}

// nextDue returns the earliest retry deadline for link, falling back to retrySleepMost on store read errors.
func (g *Gateway) nextDue(ctx context.Context, link *Link) (time.Time, bool) {
	deliveries, ok := g.ledger(link)
	if !ok {
		return time.Time{}, false
	}
	rows, err := deliveries.Failed(ctx)
	if err != nil {
		if ctx.Err() == nil {
			link.Log().Warn().Err(err).Msg("Could not read delivery obligations, retrying later")
		}
		return time.Now().Add(retrySleepMost), true
	}
	return nextRetry(rows, link.Platform.Name, link.Profile(), time.Now())
}

// retry claims and redelivers due failed obligations for link.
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
		link.Log().Warn().Err(err).Msg("Could not read due delivery obligations")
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
		link.Log().Warn().Err(err).Msg("Could not claim due delivery obligations")
		return
	}
	for _, claim := range claims {
		g.redeliver(ctx, link, claim)
	}
}

// reclaim recovers pending delivery obligations for link and any borrowed profile links sharing its connection.
func (g *Gateway) reclaim(link *Link) {
	for _, target := range append([]*Link{link}, g.lends(link)...) {
		g.swept(target)
	}
}

// swept recovers obligations left by dead processes on connect, then runs due runtime retries and arms the timer.
func (g *Gateway) swept(link *Link) {
	deliveries, ok := g.ledger(link)
	if !ok {
		return
	}
	ctx := link.ctx
	owners, err := deliveries.Owners(ctx)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Could not list delivery obligation owners")
	}
	// Any owner PID not live here is treated as dead during recovery.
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
		link.Log().Debug().Msg("Deferring dead-process obligation recovery to a process with a process key")
	case err != nil:
		link.Log().Warn().Err(err).Msg("Could not recover dead-process delivery obligations")
	}
	for _, claim := range claims {
		// Flood-limited obligations remain failed until their retry timer expires.
		if !claim.Adopted {
			g.redeliver(ctx, link, claim)
		}
	}
	g.retry(ctx, link)
	g.rearm(link)
}

// redeliver sends a claimed obligation with any required restart marker, resuming partial multi-part progress.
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
		// Preserve already-delivered parts and post the restart marker separately ahead of remaining content.
		markdown = claim.Content
		if marker != "" {
			told, _, err = g.posts(ctx, link, chat, strings.TrimSpace(marker), sending{role: Answer})
		}
	}
	if err == nil {
		sent, made, err = g.posts(ctx, link, chat, markdown, sending{role: Answer, from: from})
	}
	// Release claim without consuming an attempt if disconnected or canceled before sending anything.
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
		// Track posted message IDs for reply reaction storage.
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
		if row != 0 && r.Replaced != nil && r.Replaced.Message == row {
			r.Replaced = nil
		}
	case row != 0:
		// Save partial progress for the next retry.
		r.Partly = &made
	}
	r.mu.Unlock()
	if err == nil {
		if row != 0 {
			g.clearReplaced(ctx, link, r, row)
		}
		link.Log().Info().Str("chat", link.Hashed(chat.ID)).Str("obligation", claim.ID).Int("attempt", claim.Attempts).
			Msg("Redelivered pending chat reply")
		// Mirror delivered reply into shared group chat context.
		shown, _ := g.media(link.Config, claim.Content)
		g.posted(ctx, link, r, chat, sent.IDs, shown)
		if chat.Thread != "" && chat.Kind != Direct {
			g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
		}
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not save obligation delivery progress")
	}
}

// unclaim releases an unstarted runtime claim back to the queue without consuming an attempt.
func (g *Gateway) unclaim(ctx context.Context, link *Link, deliveries sessions.Deliveries, claim authority.ClaimedObligation) {
	failure := reconnectOnly
	if authority.IsFlood(claim.LastError) {
		failure = claim.LastError
	}
	if _, err := deliveries.ReleaseRuntimeClaim(context.WithoutCancel(ctx), claim.ID, failure); err != nil {
		link.Log().Warn().Str("obligation", claim.ID).Err(err).Msg("Could not release unstarted delivery obligation claim")
	}
}

// owing finds the route and transcript row ID matching claim, returning 0 if the row is not found.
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

// crashLeft settles an interrupted turn that already wrote its final answer, recording it as a crash-left obligation.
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
	// Only recover a final assistant answer written during the interrupted turn.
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
		// Record the obligation with its message timestamp so startup recovery applies the restart marker.
		if err := deliveries.RecordCrashLeft(context.WithoutCancel(ctx), obligation, last.GetTime().AsTime()); err != nil {
			// Leave the turn unresolved on failure so resume retries it.
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Could not record interrupted reply as delivery obligation")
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
	// Without the ledger (or once already sent), settle the turn so catch-up handles any plain delivery.
	settleCut(ctx, link, store, turn)
	return kept
}

// ledgerInstance identifies the gateway process when opening store epochs.
const ledgerInstance = "gateway"

// liveEpoch returns the active store epoch, starting a new one if none is live.
func liveEpoch(ctx context.Context, store sessions.Store) (authority.Epoch, error) {
	epochs := store.Epochs()
	epoch, live, err := epochs.CurrentEpoch(ctx)
	if err != nil || live {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, ledgerInstance)
}

// cutTurnOf returns the newest interrupted turn in session's admission ledger, or false if none.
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

// settleCut resolves an interrupted turn when the answer is already in the transcript, retrying once on stale epoch.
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
		link.Log().Warn().Str("session", turn.Session).Err(err).Msg("Could not settle interrupted turn with existing answer")
	}
}

// crashedAt returns the transcript row ID recorded by crashLeft for r on this link, or 0.
func (l *Link) crashedAt(r *route) int64 {
	r.mu.Lock()
	key := r.Key
	r.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.crashed[key]
}
