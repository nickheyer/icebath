package runner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Delivery queue states. DeliveryUnknown marks a non-keyed delivery interrupted mid-send.
const (
	DeliveryWaiting   = "waiting"
	DeliverySending   = "sending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
	DeliveryUnknown   = "unknown"
)

// takenAtOnce caps the number of queued deliveries claimed per pass.
const takenAtOnce = 20

// Queued represents a persisted delivery queue entry.
type Queued struct {
	ID string
	// Batch, Run, Source, Origin, and Title identify the originating delivery batch and run (Run is empty if standalone).
	Batch, Run, Source, Origin, Title string
	Address                           string
	// Failure marks run failure notices; Keyed marks targets that deduplicate by delivery ID.
	Failure, Keyed bool
	// State is one of the Delivery* constants; Tries is the attempt count; Next is the next retry time.
	State string
	Tries int
	Next  time.Time
	// Err records the last failure or abandonment reason.
	Err string
	// Held gives the reason delivery is paused (for example, profile paused), or empty if active.
	Held             string
	Created, Updated time.Time
}

// enqueue persists all batch parcels to the profile delivery queue as waiting rows. A row this process tries at once is reserved for it,
// so no other process's keeper takes it before the first try here, and a row never claimed for sending is never mistaken for one whose
// send was cut off: if this process exits first, the reservation dies with it and a keeper sends the row as an ordinary waiting one.
func (r *Runner) enqueue(cfg *config.Config, call *batch) error {
	if err := r.presence(); err != nil {
		return err
	}
	now := time.Now()
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		for _, p := range call.parcels {
			payload, err := json.Marshal(p.delivery)
			if err != nil {
				return err
			}
			owner, pid := r.services.own(), os.Getpid()
			if p.sending.Held != "" {
				owner, pid = "", 0
			}
			if _, err := tx.Exec(`INSERT INTO deliveries (id, batch, run, source, origin, title, address, failure, payload, keyed, state, next_at,
				created_at, updated_at, owner, pid) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, p.id, p.batch, p.run, p.source, p.origin,
				p.title, p.address, p.delivery.Failure, string(payload), p.keyed, DeliveryWaiting, stamp(now), stamp(now), stamp(now), owner,
				pid); err != nil {
				return err
			}
		}
		return summarize(tx, call.parcels[0].run)
	})
	if err != nil {
		return err
	}
	r.mu.Lock()
	for _, p := range call.parcels {
		p.sending.State = DeliveryWaiting
		if p.sending.Held == "" {
			r.reserved[p.id] = struct{}{}
		}
	}
	r.mu.Unlock()
	return nil
}

// claimOwn claims for sending a row this process reserved when it queued it, recording the delivery try in the ledger, and reports whether
// the row is now this process's to send. A row dropped before its first try gives the parcel its settled state instead. A claim the
// ledger refused leaves the row to this process's keeper, which sends it once the ledger takes writes again.
func (r *Runner) claimOwn(cfg *config.Config, p *parcel) bool {
	defer func() {
		r.mu.Lock()
		delete(r.reserved, p.id)
		r.mu.Unlock()
	}()
	now := time.Now()
	claimed := false
	var state, why string
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE deliveries SET state = ?, updated_at = ? WHERE id = ? AND state = ? AND owner = ?", DeliverySending,
			stamp(now), p.id, DeliveryWaiting, r.services.own())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return tx.QueryRow("SELECT state, error FROM deliveries WHERE id = ?", p.id).Scan(&state, &why)
		}
		if p.attempt, err = r.trying(tx, p, now); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if claimed {
		r.mu.Lock()
		p.sending.State = DeliverySending
		r.mu.Unlock()
		return true
	}
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("delivery", p.id).Err(err).Msg("Failed to claim a queued delivery, so the keeper sends it")
		r.nudge()
	}
	r.mu.Lock()
	if state != "" {
		p.sending.State = state
	}
	switch {
	case err != nil, state == DeliveryWaiting, state == DeliverySending:
		// The row is still to be sent, by the keeper here or by the process that took it, so the batch waits for its outcome.
		p.sending.Next = now
	case state == DeliveryDelivered:
		p.sending.Delivered, p.sending.Next, p.sending.Held, p.sending.Err = true, time.Time{}, "", why
	default:
		// A reserved row turns failed only when someone drops it before its first try.
		p.sending.Next, p.sending.Held, p.sending.Err = time.Time{}, "", why
		p.sending.Unknown, p.sending.Dropped = state == DeliveryUnknown, state == DeliveryFailed
	}
	r.mu.Unlock()
	return false
}

// pendingOwner reports whether a row reserved or claimed by owner still waits on that owner: this process while its first try is pending,
// or another icebath process that is still running. gone caches the owners found gone in one pass.
func (r *Runner) pendingOwner(id, owner string, gone map[string]bool) bool {
	switch {
	case owner == "":
		return false
	case owner == r.services.known():
		r.mu.Lock()
		_, mine := r.reserved[id]
		r.mu.Unlock()
		return mine
	}
	exited, known := gone[owner]
	if !known {
		exited = r.ownerGone(owner)
		gone[owner] = exited
	}
	return !exited
}

// trying inserts a claimed delivery attempt into the ledger and returns its attempt ID.
func (r *Runner) trying(tx *sql.Tx, p *parcel, now time.Time) (string, error) {
	id := strs.Random(16)
	_, err := tx.Exec(`INSERT INTO attempts (id, kind, run, source, origin, title, attempt, owner, pid, status, claimed_at, started_at, address,
		delivery) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, KindDelivery, p.run, p.source, p.origin, p.title, p.tries+1,
		r.services.own(), os.Getpid(), AttemptClaimed, stamp(now), stamp(now), p.address, p.id)
	return id, err
}

// summarize updates the aggregate delivery outcome on the latest run attempt in the ledger.
func summarize(tx *sql.Tx, run string) error {
	if run == "" {
		return nil
	}
	rows, err := tx.Query("SELECT state FROM deliveries WHERE run = ?", run)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	total := 0
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			rows.Close()
			return err
		}
		counts[state]++
		total++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var outcome string
	switch {
	case total == 0:
		// A run without deliveries keeps the outcome its source recorded with Unsent.
		return nil
	case counts[DeliveryWaiting]+counts[DeliverySending] > 0:
		outcome = OutcomeWaiting
	case counts[DeliveryUnknown] > 0:
		outcome = OutcomeUnknown
	case counts[DeliveryDelivered] == total:
		outcome = OutcomeDelivered
	case counts[DeliveryDelivered] > 0:
		outcome = OutcomePartly
	default:
		outcome = OutcomeGivenUp
	}
	_, err = tx.Exec(`UPDATE attempts SET outcome = ? WHERE id = (SELECT id FROM attempts WHERE run = ? AND kind = ? ORDER BY attempt DESC,
		claimed_at DESC LIMIT 1)`, outcome, run, KindRun)
	return err
}

// Unsent records on the run's ledger attempt why the run sent nothing (OutcomeSilent, OutcomeWithheld or OutcomeLocal). A run that
// queued deliveries keeps the summary of their states instead.
func (r *Runner) Unsent(run *Run, outcome string) {
	if run == nil || outcome == "" {
		return
	}
	r.ledgered(run.Profile, "run outcome", func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE attempts SET outcome = ? WHERE id = (SELECT id FROM attempts WHERE run = ? AND kind = ? ORDER BY attempt DESC,
			claimed_at DESC LIMIT 1) AND NOT EXISTS (SELECT 1 FROM deliveries WHERE run = ?)`, outcome, run.ID, KindRun, run.ID)
		return err
	})
}

// quietOutcomes are run outcomes whose run produced no message for anyone: nothing to send, a withheld failure notice, a result kept
// only locally, or no outcome recorded.
var quietOutcomes = []any{"", OutcomeSilent, OutcomeWithheld, OutcomeLocal}

// LastOutcome returns the delivery outcome of the newest run of origin from source that produced a message for someone, reading the
// whole retained ledger so a long quiet stretch cannot hide an unseen result. It returns empty when no such run is in the ledger.
func (r *Runner) LastOutcome(cfg *config.Config, source, origin string) (string, error) {
	db, ok, err := r.existing(cfg.Profile())
	if !ok {
		return "", err
	}
	var outcome string
	err = db.QueryRow(`SELECT outcome FROM attempts WHERE kind = ? AND source = ? AND origin = ? AND status <> ? AND outcome NOT IN (?, ?, ?, ?)
		ORDER BY claimed_at DESC, id DESC LIMIT 1`, append([]any{KindRun, source, origin, AttemptMissed}, quietOutcomes...)...).Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return outcome, err
}

// claimDue atomically claims up to takenAtOnce due deliveries whose targets can send from this process. Waiting rows held by a stopped
// service or an unready target are passed over, so they never crowd out deliverable rows behind them; a row whose target stayed unready
// for the whole retry window is given up.
func (r *Runner) claimDue(cfg *config.Config) ([]*parcel, error) {
	if err := r.presence(); err != nil {
		return nil, err
	}
	now := time.Now()
	giveUp := cfg.GetDuration(runnerconfig.DeliveryGiveUp)
	var out []*parcel
	var expired []*parcel
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, batch, run, source, origin, title, address, payload, keyed, tries, created_at, owner FROM deliveries
			WHERE state = ? AND (next_at IS NULL OR next_at <= ?) ORDER BY next_at, created_at`, DeliveryWaiting, stamp(now))
		if err != nil {
			return err
		}
		var due []*parcel
		owners := map[string]string{}
		for rows.Next() {
			p := &parcel{}
			var payload, owner string
			var created sql.NullString
			if err := rows.Scan(&p.id, &p.batch, &p.run, &p.source, &p.origin, &p.title, &p.address, &payload, &p.keyed, &p.tries,
				&created, &owner); err != nil {
				rows.Close()
				return err
			}
			owners[p.id] = owner
			p.created = unstamp(created)
			if json.Unmarshal([]byte(payload), &p.delivery) != nil {
				p.delivery = Delivery{Title: p.title, Source: p.source, Origin: p.origin}
			}
			p.delivery.ID = p.id
			due = append(due, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// Readiness is asked once per target kind in this pass, because every waiting row is walked while the ledger is held for writing.
		type readiness struct {
			why     string
			unready bool
		}
		kinds := map[string]readiness{}
		gone := map[string]bool{}
		for _, p := range due {
			if len(out) >= takenAtOnce {
				break
			}
			// A row reserved for a first try that is still pending, here or in a running process, is that process's to send.
			if r.pendingOwner(p.id, owners[p.id], gone) {
				continue
			}
			kind, _, _ := strings.Cut(p.address, ":")
			kind = strings.ToLower(kind)
			known, ok := kinds[kind]
			if !ok {
				known.why = r.downed(cfg, p.address)
				known.unready = known.why != "" && r.unready(cfg, p.address)
				kinds[kind] = known
			}
			if why := known.why; why != "" {
				if giveUp > 0 && !p.created.IsZero() && now.Sub(p.created) > giveUp && known.unready {
					why = strs.Full(why) + " Abandoned after it stayed unavailable for the whole " + strs.Span(giveUp) + " retry window."
					if _, err := tx.Exec(`UPDATE deliveries SET state = ?, next_at = NULL, error = ?, updated_at = ? WHERE id = ? AND state = ?`,
						DeliveryFailed, why, stamp(now), p.id, DeliveryWaiting); err != nil {
						return err
					}
					if err := summarize(tx, p.run); err != nil {
						return err
					}
					p.sending = &Sending{ID: p.id, Address: p.address, Tries: p.tries, Err: why, Failure: p.delivery.Failure,
						State: DeliveryFailed}
					expired = append(expired, p)
				}
				continue
			}
			result, err := tx.Exec("UPDATE deliveries SET state = ?, owner = ?, pid = ?, updated_at = ? WHERE id = ? AND state = ?", DeliverySending,
				r.services.own(), os.Getpid(), stamp(now), p.id, DeliveryWaiting)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				continue
			}
			if p.attempt, err = r.trying(tx, p, now); err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	if err == nil {
		for _, p := range expired {
			sending := *p.sending
			r.followed(func(follower Follower) { follower.Delivered(p.source, sending) })
			r.Tell(cfg, "Delivery failed for "+strs.Filled(p.title, "a run")+". "+Problem(p.address, sending.Err))
			r.settleWaiting(p.batch, p.id, sending)
		}
	}
	return out, err
}

// settleWaiting updates an in-process batch waiting on parcel id with its final sending state.
func (r *Runner) settleWaiting(batch, id string, sending Sending) {
	r.mu.Lock()
	call := r.batches[batch]
	if call != nil {
		for _, mine := range call.parcels {
			if mine.id == id && mine.sending != nil {
				*mine.sending = sending
			}
		}
	}
	r.mu.Unlock()
	if call != nil {
		r.settleBatch(call)
	}
}

// sendDue claims and delivers all due queued items for cfg, updating any waiting in-memory batch.
func (r *Runner) sendDue(ctx context.Context, cfg *config.Config) {
	for {
		due, err := r.claimDue(cfg)
		if err != nil || len(due) == 0 {
			return
		}
		for _, p := range due {
			r.mu.Lock()
			call := r.batches[p.batch]
			if call != nil {
				for _, mine := range call.parcels {
					if mine.id == p.id {
						p.sending = mine.sending
					}
				}
			}
			if p.sending != nil {
				p.sending.State = DeliverySending
			}
			r.mu.Unlock()
			r.tried(cfg, p, r.deliverOne(ctx, cfg, p.address, p.delivery))
			if call != nil {
				r.settleBatch(call)
			}
		}
		if len(due) < takenAtOnce || ctx.Err() != nil {
			return
		}
	}
}

// orphaned resolves deliveries stuck in DeliverySending from exited runner instances: keyed deliveries are re-queued, and non-keyed
// deliveries become DeliveryUnknown so they are never sent twice.
func (r *Runner) orphaned(cfg *config.Config) {
	type left struct {
		id, owner, run, source, title, address string
		keyed, failure                         bool
	}
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return
	}
	rows, err := db.Query("SELECT id, owner, run, source, title, address, keyed, failure FROM deliveries WHERE state = ? AND owner != ?",
		DeliverySending, r.services.own())
	if err != nil {
		return
	}
	var found []left
	for rows.Next() {
		var l left
		if rows.Scan(&l.id, &l.owner, &l.run, &l.source, &l.title, &l.address, &l.keyed, &l.failure) == nil && r.ownerGone(l.owner) {
			found = append(found, l)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	for _, l := range found {
		now := time.Now()
		state, status, outcome := DeliveryWaiting, AttemptFailed, OutcomeWaiting
		why := "icebath exited during delivery; retrying because the target deduplicates deliveries."
		next := stamp(now)
		if !l.keyed {
			state, status, outcome, next = DeliveryUnknown, AttemptUnknown, OutcomeUnknown, nil
			why = "icebath exited during delivery, so arrival is unknown. It was not retried to avoid duplicates."
		}
		changed := false
		r.ledgered(cfg.Profile(), "orphaned delivery", func(tx *sql.Tx) error {
			result, err := tx.Exec(`UPDATE deliveries SET state = ?, next_at = ?, error = ?, updated_at = ?, owner = '', pid = 0
				WHERE id = ? AND state = ? AND owner = ?`, state, next, why, stamp(now), l.id, DeliverySending, l.owner)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return err
			}
			changed = true
			if _, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ?, outcome = ? WHERE kind = ? AND delivery = ?
				AND status = ?`, status, stamp(now), why, outcome, KindDelivery, l.id, AttemptClaimed); err != nil {
				return err
			}
			return summarize(tx, l.run)
		})
		if !changed || l.keyed {
			continue
		}
		sending := Sending{ID: l.id, Address: l.address, Err: why, Unknown: true, Failure: l.failure, State: DeliveryUnknown}
		r.followed(func(follower Follower) { follower.Delivered(l.source, sending) })
		r.Tell(cfg, "Delivery status for "+strs.Filled(l.title, "a run")+" to "+l.address+" is unknown. "+why)
	}
}

// stranded marks run attempts from exited runner instances as interrupted when their live record file is missing.
func (r *Runner) stranded(cfg *config.Config) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return
	}
	rows, err := db.Query("SELECT id, owner, run FROM attempts WHERE kind = ? AND status IN (?, ?) AND owner != ?", KindRun, AttemptClaimed,
		AttemptRunning, r.services.own())
	if err != nil {
		return
	}
	type left struct {
		id, owner, run string
	}
	var found []left
	for rows.Next() {
		var l left
		if rows.Scan(&l.id, &l.owner, &l.run) == nil && !fsx.IsFile(r.livePath(cfg.Profile(), l.run, recordExt)) && r.ownerGone(l.owner) {
			found = append(found, l)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	for _, l := range found {
		r.ledgered(cfg.Profile(), "stranded run", func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ? WHERE id = ? AND status IN (?, ?) AND owner = ?`,
				AttemptInterrupted, stamp(time.Now()), "The icebath process exited before the run finished and left no recovery record.", l.id,
				AttemptClaimed, AttemptRunning, l.owner)
			return err
		})
	}
}

// queued returns the count of pending/in-flight deliveries and the earliest actionable retry timestamp (zero if paused or none eligible).
func (r *Runner) queued(cfg *config.Config) (int, time.Time) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return 0, time.Time{}
	}
	rows, err := db.Query("SELECT id, state, address, next_at, owner FROM deliveries WHERE state IN (?, ?) ORDER BY next_at", DeliveryWaiting,
		DeliverySending)
	if err != nil {
		return 0, time.Time{}
	}
	defer rows.Close()
	held := r.Held(cfg.Profile()) != ""
	count := 0
	var due time.Time
	gone := map[string]bool{}
	for rows.Next() {
		var id, state, address, owner string
		var next sql.NullString
		if rows.Scan(&id, &state, &address, &next, &owner) != nil {
			continue
		}
		count++
		// A row whose first try is pending in a running process is not due for the keeper, which would otherwise wake every second.
		if state == DeliveryWaiting && due.IsZero() && !held && !r.pendingOwner(id, owner, gone) && r.downed(cfg, address) == "" {
			due = unstamp(next)
			if due.IsZero() {
				due = time.Now()
			}
		}
	}
	if rows.Err() != nil {
		return 0, time.Time{}
	}
	return count, due
}

// Deliveries returns queued deliveries for cfg matching run and states (or all states if empty), newest first, up to limit (default 100).
func (r *Runner) Deliveries(cfg *config.Config, run string, limit int, states ...string) ([]Queued, error) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return nil, err
	}
	var where []string
	var args []any
	if run != "" {
		where, args = append(where, "run = ?"), append(args, run)
	}
	if len(states) > 0 {
		where = append(where, "state IN (?"+strings.Repeat(", ?", len(states)-1)+")")
		for _, state := range states {
			args = append(args, state)
		}
	}
	statement := "SELECT id, batch, run, source, origin, title, address, failure, keyed, state, tries, next_at, error, created_at, updated_at " +
		"FROM deliveries"
	if len(where) > 0 {
		statement += " WHERE " + strings.Join(where, " AND ")
	}
	if limit <= 0 {
		limit = defaultRead
	}
	rows, err := db.Query(statement+" ORDER BY created_at DESC, id DESC LIMIT ?", append(args, min(limit, mostRead))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := r.Held(cfg.Profile())
	var out []Queued
	for rows.Next() {
		var q Queued
		var next, created, updated sql.NullString
		if err := rows.Scan(&q.ID, &q.Batch, &q.Run, &q.Source, &q.Origin, &q.Title, &q.Address, &q.Failure, &q.Keyed, &q.State, &q.Tries,
			&next, &q.Err, &created, &updated); err != nil {
			return nil, err
		}
		q.Next, q.Created, q.Updated = unstamp(next), unstamp(created), unstamp(updated)
		if q.State == DeliveryWaiting {
			q.Held = cmp.Or(held, r.downed(cfg, q.Address))
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// Resend re-queues a failed or unconfirmed delivery by resetting its attempt counter and window.
func (r *Runner) Resend(cfg *config.Config, id string) (string, error) {
	now := time.Now()
	changed := false
	var address string
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE deliveries SET state = ?, tries = 0, next_at = ?, error = '', created_at = ?, updated_at = ?
			WHERE id = ? AND state IN (?, ?)`, DeliveryWaiting, stamp(now), stamp(now), stamp(now), id, DeliveryFailed, DeliveryUnknown)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if changed = n == 1; !changed || err != nil {
			return err
		}
		return tx.QueryRow("SELECT address FROM deliveries WHERE id = ?", id).Scan(&address)
	})
	switch {
	case err != nil:
		return "", err
	case !changed:
		return "", fmt.Errorf("No failed or unconfirmed delivery %s was found. List the deliveries again with /runs deliveries.", id)
	}
	// Asking to send again to a destination marked gone is asking to try it again.
	kind, rest, _ := strings.Cut(address, ":")
	if target := r.target(cfg, kind); target != nil {
		key, _ := deadKey(cfg, target, rest)
		r.unbury(cfg, key)
	}
	r.nudge()
	if r.Held(cfg.Profile()) != "" {
		return "Delivery will retry once icebath is resumed.", nil
	}
	return "Delivery will retry within a few seconds.", nil
}

// Drop cancels a pending delivery so it will not be sent.
func (r *Runner) Drop(cfg *config.Config, id string) (string, error) {
	dropped, err := r.drop(cfg, "Dropped by user before delivery.", "id = ?", id)
	switch {
	case err != nil:
		return "", err
	case dropped == 0:
		return "", fmt.Errorf("No delivery %s waits for a try. List the deliveries again with /runs deliveries.", id)
	}
	return "Delivery dropped.", nil
}

// DropOf drops the deliveries of the newest run of origin from source that still wait for a try, so a run stopped while it delivers
// sends nothing more, and returns how many it dropped. A delivery being sent at that moment cannot be called back, and the deliveries of
// earlier runs are left alone.
func (r *Runner) DropOf(cfg *config.Config, source, origin, why string) int {
	if !fsx.IsFile(filepath.Join(r.folder(cfg.Profile()), ledgerFile)) {
		return 0
	}
	why = "Not sent, because the run was stopped: " + strs.Full(cmp.Or(strings.TrimSpace(why), stopAsked))
	dropped, err := r.drop(cfg, why, `run <> '' AND run = (SELECT run FROM attempts WHERE kind = ? AND source = ? AND origin = ? AND run <> ''
		ORDER BY claimed_at DESC, id DESC LIMIT 1)`, KindRun, source, origin)
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("origin", origin).Err(err).Msg("Failed to drop the deliveries of a stopped run")
	}
	return dropped
}

// drop settles as failed with why every waiting delivery that matches where, and tells this process's batches and followers, so a
// caller waiting on a dropped delivery hears that it settled. It returns how many it dropped.
func (r *Runner) drop(cfg *config.Config, why, where string, args ...any) (int, error) {
	type dropped struct {
		id, batch, run, source, address string
		failure                         bool
		tries                           int
	}
	now := time.Now()
	var found []dropped
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id, batch, run, source, address, failure, tries FROM deliveries WHERE state = ? AND "+where,
			append([]any{DeliveryWaiting}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var d dropped
			if err := rows.Scan(&d.id, &d.batch, &d.run, &d.source, &d.address, &d.failure, &d.tries); err != nil {
				rows.Close()
				return err
			}
			found = append(found, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		runs := map[string]bool{}
		kept := found[:0]
		for _, d := range found {
			result, err := tx.Exec("UPDATE deliveries SET state = ?, next_at = NULL, error = ?, updated_at = ?, owner = '', pid = 0 WHERE id = ? "+
				"AND state = ?", DeliveryFailed, why, stamp(now), d.id, DeliveryWaiting)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				continue
			}
			kept = append(kept, d)
			runs[d.run] = true
		}
		found = kept
		for run := range runs {
			if err := summarize(tx, run); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, d := range found {
		sending := Sending{ID: d.id, Address: d.address, Tries: d.tries, Err: why, Failure: d.failure, Dropped: true, State: DeliveryFailed}
		r.followed(func(follower Follower) { follower.Delivered(d.source, sending) })
		r.settleWaiting(d.batch, d.id, sending)
	}
	return len(found), nil
}

// overlay refreshes Sent on records from the delivery queue so stale snapshots reflect subsequent retries or drops.
func (r *Runner) overlay(profile string, records []Record) {
	if len(records) == 0 || !fsx.IsFile(filepath.Join(r.folder(profile), ledgerFile)) {
		return
	}
	cfg := r.Settings(profile)
	ids := make([]any, len(records))
	for i, record := range records {
		ids[i] = record.ID
	}
	db, err := r.ledger(profile)
	if err != nil {
		return
	}
	rows, err := db.Query("SELECT run, id, address, failure, state, tries, next_at, error FROM deliveries WHERE run IN (?"+
		strings.Repeat(", ?", len(ids)-1)+") ORDER BY created_at, id", ids...)
	if err != nil {
		return
	}
	defer rows.Close()
	held := r.Held(profile)
	byRun := map[string][]Sending{}
	for rows.Next() {
		var run, state string
		var next sql.NullString
		var s Sending
		if rows.Scan(&run, &s.ID, &s.Address, &s.Failure, &state, &s.Tries, &next, &s.Err) != nil {
			continue
		}
		s.State = state
		switch state {
		case DeliveryDelivered:
			// A delivered row keeps only the note of a part that did not arrive.
			s.Delivered = true
		case DeliveryUnknown:
			s.Unknown = true
		case DeliveryWaiting:
			s.Next = unstamp(next)
			if s.Held = cmp.Or(held, r.downed(cfg, s.Address)); s.Held != "" && s.Next.IsZero() {
				s.Next = time.Now()
			}
		case DeliverySending:
			s.Next = time.Now()
		}
		byRun[run] = append(byRun[run], s)
	}
	if rows.Err() != nil {
		return
	}
	for i := range records {
		if sent, ok := byRun[records[i].ID]; ok {
			records[i].Sent = sent
		}
	}
}
