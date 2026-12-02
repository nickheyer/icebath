package runner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a result stands at a place, as the queue keeps it: waiting for its next try, being sent, delivered, given up, or of unknown arrival
// as icebath ended while it was sent
const (
	DeliveryWaiting   = "waiting"
	DeliverySending   = "sending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
	DeliveryUnknown   = "unknown"
)

// Most results the keeper takes from the queue of one profile in one pass
const takenAtOnce = 20

// One result for one place, as the queue keeps it
type Queued struct {
	ID string
	// Call of Deliver it came from, the run it is of, empty for one of no run, what started that and what of it, and its title
	Batch, Run, Source, Origin, Title string
	Address                           string
	// It tells why the run failed, and its place refuses it a second time
	Failure, Keyed bool
	// One of the Delivery states, the tries made, and when the next goes, zero for none
	State string
	Tries int
	Next  time.Time
	// Why the last try failed, or why it was given up
	Err string
	// Why it waits without being tried now, such as icebath being paused; empty when it does not
	Held             string
	Created, Updated time.Time
}

// Keeps the places of the call in the profile's queue before any is sent, those that go now taken by this icebath, each with a try of it
// in the ledger
func (r *Runner) enqueue(cfg *config.Config, call *batch) error {
	if err := r.presence(); err != nil {
		return err
	}
	now := time.Now()
	return r.write(cfg.Profile(), func(tx *sql.Tx) error {
		for _, p := range call.parcels {
			payload, err := json.Marshal(p.delivery)
			if err != nil {
				return err
			}
			state, owner, pid, next := DeliverySending, r.services.id, os.Getpid(), any(nil)
			if p.sending.Held != "" {
				state, owner, pid, next = DeliveryWaiting, "", 0, stamp(now)
			}
			if _, err := tx.Exec(`INSERT INTO deliveries (id, batch, run, source, origin, title, address, failure, payload, keyed, state, next_at,
				created_at, updated_at, owner, pid) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, p.id, p.batch, p.run, p.source, p.origin,
				p.title, p.address, p.delivery.Failure, string(payload), p.keyed, state, next, stamp(now), stamp(now), owner, pid); err != nil {
				return err
			}
			if state == DeliverySending {
				if p.attempt, err = r.trying(tx, p, now); err != nil {
					return err
				}
			}
		}
		return summarize(tx, call.parcels[0].run)
	})
}

// Writes the try of the place about to go into the ledger, as this icebath's, answering its id
func (r *Runner) trying(tx *sql.Tx, p *parcel, now time.Time) (string, error) {
	id := strs.Random(16)
	_, err := tx.Exec(`INSERT INTO attempts (id, kind, run, source, origin, title, attempt, owner, pid, status, claimed_at, started_at, address,
		delivery) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, KindDelivery, p.run, p.source, p.origin, p.title, p.tries+1,
		r.services.id, os.Getpid(), AttemptClaimed, stamp(now), stamp(now), p.address, p.id)
	return id, err
}

// Writes how the results of the run came out into its newest attempt: delivered, waiting, given up, partly delivered or of unknown
// arrival; nothing for a delivery of no run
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
	outcome := ""
	switch {
	case total == 0:
	case counts[DeliveryWaiting]+counts[DeliverySending] > 0:
		outcome = "waiting"
	case counts[DeliveryUnknown] > 0:
		outcome = "unknown"
	case counts[DeliveryDelivered] == total:
		outcome = "delivered"
	case counts[DeliveryDelivered] > 0:
		outcome = "partly delivered"
	default:
		outcome = "given up"
	}
	_, err = tx.Exec(`UPDATE attempts SET outcome = ? WHERE id = (SELECT id FROM attempts WHERE run = ? AND kind = ? ORDER BY attempt DESC,
		claimed_at DESC LIMIT 1)`, outcome, run, KindRun)
	return err
}

// Takes the results of the profile due now that no stop holds and whose service no person took down, each moved to being sent by this
// icebath in one transaction, so no two icebaths send one
func (r *Runner) claimDue(cfg *config.Config) ([]*parcel, error) {
	if err := r.presence(); err != nil {
		return nil, err
	}
	now := time.Now()
	var out []*parcel
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, batch, run, source, origin, title, address, payload, keyed, tries, created_at FROM deliveries
			WHERE state = ? AND (next_at IS NULL OR next_at <= ?) ORDER BY next_at, created_at LIMIT ?`, DeliveryWaiting, stamp(now), takenAtOnce)
		if err != nil {
			return err
		}
		var due []*parcel
		for rows.Next() {
			p := &parcel{}
			var payload string
			var created sql.NullString
			if err := rows.Scan(&p.id, &p.batch, &p.run, &p.source, &p.origin, &p.title, &p.address, &payload, &p.keyed, &p.tries,
				&created); err != nil {
				rows.Close()
				return err
			}
			p.created = unstamp(created)
			if json.Unmarshal([]byte(payload), &p.delivery) != nil {
				p.delivery = Delivery{Title: p.title, Source: p.source, Origin: p.origin}
			}
			p.delivery.ID = p.id
			due = append(due, p)
		}
		rows.Close()
		for _, p := range due {
			if r.downed(cfg, p.address) != "" {
				continue
			}
			result, err := tx.Exec("UPDATE deliveries SET state = ?, owner = ?, pid = ?, updated_at = ? WHERE id = ? AND state = ?", DeliverySending,
				r.services.id, os.Getpid(), stamp(now), p.id, DeliveryWaiting)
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
	return out, err
}

// Sends the results of the profile due now, as the keeper does, each told to the call of this icebath it came from when there is one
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

// Settles the results an icebath that ended was sending: one for a place that refuses a second time goes again, any other is of unknown
// arrival and is not sent again, so it never arrives twice, which the profile's windows are told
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
		DeliverySending, r.services.id)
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
	for _, l := range found {
		now := time.Now()
		state, status, outcome := DeliveryWaiting, AttemptFailed, "waiting"
		why := "icebath ended while it was being sent, so it goes again, and the place refuses it if it took it already."
		next := stamp(now)
		if !l.keyed {
			state, status, outcome, next = DeliveryUnknown, AttemptUnknown, "unknown", nil
			why = "icebath ended while it was being sent, so whether it reached the place is not known. It was not sent again, so it " +
				"never arrives twice."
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
		sending := Sending{ID: l.id, Address: l.address, Err: why, Unknown: true, Failure: l.failure}
		r.followed(func(follower Follower) { follower.Delivered(l.source, sending) })
		r.Tell(cfg, "A result of "+strs.Filled(l.title, "a run")+" may not have reached "+l.address+". "+why)
	}
}

// Closes the attempts of runs an icebath that ended left going with nothing to take them up from, their live record gone: interrupted
func (r *Runner) stranded(cfg *config.Config) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return
	}
	rows, err := db.Query("SELECT id, owner, run FROM attempts WHERE kind = ? AND status IN (?, ?) AND owner != ?", KindRun, AttemptClaimed,
		AttemptRunning, r.services.id)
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
	for _, l := range found {
		r.ledgered(cfg.Profile(), "stranded run", func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ? WHERE id = ? AND status IN (?, ?) AND owner = ?`,
				AttemptInterrupted, stamp(time.Now()), "The icebath that ran it ended before it did, and left nothing to take it up from.", l.id,
				AttemptClaimed, AttemptRunning, l.owner)
			return err
		})
	}
}

// How many results of the profile wait to be delivered or are being sent, and when the first that may go now is due: zero while a stop
// holds the profile or none waits but those whose service a person took down
func (r *Runner) queued(cfg *config.Config) (int, time.Time) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return 0, time.Time{}
	}
	rows, err := db.Query("SELECT state, address, next_at FROM deliveries WHERE state IN (?, ?) ORDER BY next_at", DeliveryWaiting,
		DeliverySending)
	if err != nil {
		return 0, time.Time{}
	}
	defer rows.Close()
	held := r.Held(cfg.Profile()) != ""
	count := 0
	var due time.Time
	for rows.Next() {
		var state, address string
		var next sql.NullString
		if rows.Scan(&state, &address, &next) != nil {
			continue
		}
		count++
		if state == DeliveryWaiting && due.IsZero() && !held && r.downed(cfg, address) == "" {
			due = unstamp(next)
			if due.IsZero() {
				due = time.Now()
			}
		}
	}
	return count, due
}

// Results of the profile of the settings in the states given, every state for none, the newest first, at most the limit, 100 when zero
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

// Sends again, as a person asks, a result given up or one whose arrival is not known, its tries and its time counted anew: a place that does
// not refuse a result it took may get it twice, which the person takes on by asking
func (r *Runner) Resend(cfg *config.Config, id string) (string, error) {
	now := time.Now()
	changed := false
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE deliveries SET state = ?, tries = 0, next_at = ?, error = '', created_at = ?, updated_at = ?
			WHERE id = ? AND state IN (?, ?)`, DeliveryWaiting, stamp(now), stamp(now), stamp(now), id, DeliveryFailed, DeliveryUnknown)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n == 1
		return err
	})
	switch {
	case err != nil:
		return "", err
	case !changed:
		return "", fmt.Errorf("There is no result %s given up or of unknown arrival. Open the list of deliveries again to see how they stand.", id)
	}
	r.nudge()
	if r.Held(cfg.Profile()) != "" {
		return "It is sent again once icebath is no longer paused.", nil
	}
	return "It is sent again within a few seconds.", nil
}

// Lets go, as a person asks, of a result waiting to be delivered: given up, and never sent
func (r *Runner) Drop(cfg *config.Config, id string) (string, error) {
	now := time.Now()
	changed := false
	err := r.write(cfg.Profile(), func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE deliveries SET state = ?, next_at = NULL, error = ?, updated_at = ? WHERE id = ? AND state = ?`,
			DeliveryFailed, "A person dropped it, so it was not delivered.", stamp(now), id, DeliveryWaiting)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n == 1
		if changed {
			var run string
			if err := tx.QueryRow("SELECT run FROM deliveries WHERE id = ?", id).Scan(&run); err != nil {
				return err
			}
			return summarize(tx, run)
		}
		return err
	})
	switch {
	case err != nil:
		return "", err
	case !changed:
		return "", fmt.Errorf("There is no result %s waiting to be delivered. Open the list of deliveries again to see how they stand.", id)
	}
	return "It was dropped and is not delivered.", nil
}

// The records with how their results stand at each place as the queue keeps them now, for records whose results the queue holds: a record
// written before a result settled, or by an icebath that ended, says no more than it knew then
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
		switch state {
		case DeliveryDelivered:
			s.Delivered, s.Err = true, ""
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
	for i := range records {
		if sent, ok := byRun[records[i].ID]; ok {
			records[i].Sent = sent
		}
	}
}
