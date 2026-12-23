package mail

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Maximum and default page sizes for List.
const (
	pageLimit   = 500
	pageDefault = 100
)

// Delivery column list matching the scan order.
const columns = `id, target, peer, bot, session, kind, author, handle, name, origin, reply_to, hops, category, message, text, status,
	reason, error, reply, silent, tries, cuts, run, process, expires_at, stop, wait_until, answered, created_at, updated_at, started_at, ended_at,
	fan, link, via, bearer`

// scan reads a single Delivery row.
func scan(row scanner) (Delivery, error) {
	var d Delivery
	var silent int
	var expires, until, created, updated, started, ended sql.NullInt64
	err := row.Scan(&d.ID, &d.Target, &d.Peer, &d.Bot, &d.Session, &d.Author.Kind, &d.Author.Profile, &d.Author.Handle, &d.Author.Name,
		&d.Author.Origin, &d.Author.Session, &d.Author.Hops, &d.Category, &d.Message, &d.Text, &d.Status, &d.Reason, &d.Error, &d.Reply,
		&silent, &d.Tries, &d.Cuts, &d.Run, &d.Process, &expires, &d.Stop, &until, &d.Answered, &created, &updated, &started, &ended,
		&d.Fan, &d.Link, &d.Author.Via, &d.Author.Bearer)
	if err != nil {
		return Delivery{}, err
	}
	d.Silent = silent != 0
	d.Expires, d.Until = moment(expires), moment(until)
	d.Created, d.Updated, d.Started, d.Ended = moment(created), moment(updated), moment(started), moment(ended)
	if !d.Until.IsZero() {
		d.Wait = d.Until.Sub(d.Created)
	}
	return d, nil
}

// fetch loads a Delivery by ID, returning ErrNoDelivery if missing.
func fetch(ctx context.Context, q sqlitex.Querier, id string) (Delivery, error) {
	d, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM deliveries WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Delivery{}, ErrNoDelivery
	}
	return d, err
}

// gather reads all Delivery rows from a query result.
func gather(rows *sql.Rows, err error) ([]Delivery, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// check validates a Mail payload before admission.
func (m Mail) check() error {
	switch {
	case !Shaped(m.ID):
		return refuse(causeInvalid, "Message ID must be 32 to 64 lowercase hex digits.")
	case m.Target == "" && (m.Peer == "" && m.Link == "" || m.Bot == ""):
		return refuse(causeInvalid, "Message requires a target: a local bot, a peer bot, or a bot a client relays to.")
	case m.Target != "" && (m.Peer != "" || m.Link != ""), m.Peer != "" && m.Link != "":
		return refuse(causeInvalid, "Message must target exactly one of a local bot, a peer bot, or a relayed bot.")
	case strings.TrimSpace(m.Message) == "" || strings.TrimSpace(m.Text) == "":
		return refuse(causeInvalid, "Message body cannot be empty.")
	case len(m.Text) > MaxText || len(m.Message) > MaxText:
		return refuse(causeInvalid, "Message exceeds the 1 MiB limit. Share larger content as a file and send its path.")
	case (m.Author.Kind == FromBot || m.Author.Kind == FromPeer) && m.Category == Message &&
		utf8.RuneCountInString(m.Message) > MaxMessage:
		return refuse(causeInvalid, "Bot message exceeds %d characters. Send the essentials and share larger content via a file path.", MaxMessage)
	}
	switch m.Author.Kind {
	case FromBot, FromPerson, FromJob, FromPeer:
	default:
		return refuse(causeInvalid, "Message requires a sender: a bot, user, job, or peer bot.")
	}
	switch m.Category {
	case Message, Result, Failure, Answer, Note:
	default:
		return refuse(causeInvalid, "Message category must be message, result, failure, answer, or note.")
	}
	return nil
}

// Admit inserts a delivery by ID (replaying identical payloads, rejecting conflicting ones with ErrTaken) and enforces the loop guard.
func (s *Store) Admit(ctx context.Context, mail Mail, guard Guard) (Delivery, bool, error) {
	if err := mail.check(); err != nil {
		return Delivery{}, false, err
	}
	var kept Delivery
	var replayed bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		kept, replayed, err = t.admit(ctx, mail, guard)
		return err
	})
	return kept, replayed, err
}

// admit executes Admit inside an active transaction.
func (t *tx) admit(ctx context.Context, mail Mail, guard Guard) (Delivery, bool, error) {
	var digest string
	err := t.QueryRowContext(ctx, `SELECT digest FROM deliveries WHERE id = ?`, mail.ID).Scan(&digest)
	switch {
	case err == nil && digest == mail.digest():
		kept, err := fetch(ctx, t, mail.ID)
		return kept, true, err
	case err == nil:
		return Delivery{}, false, ErrTaken
	case !errors.Is(err, sql.ErrNoRows):
		return Delivery{}, false, err
	}
	status, reason, why := Queued, "", ""
	var ended any
	if guarded(mail, guard) {
		refused, err := t.guard(ctx, mail.Target, guard)
		if err != nil {
			return Delivery{}, false, err
		}
		if refused != "" {
			status, reason, why, ended = Refused, Looping, refused, t.stamp()
		}
	}
	until := int64(0)
	if mail.Wait > 0 {
		until = t.now.Add(mail.Wait).UnixMilli()
	}
	if err := t.insert(ctx, mail, status, reason, why, until, ended); err != nil {
		return Delivery{}, false, err
	}
	kept, err := fetch(ctx, t, mail.ID)
	return kept, false, err
}

// insert writes a new delivery row for mail with the given status, reason, error, queue deadline, and end time.
func (t *tx) insert(ctx context.Context, mail Mail, status, reason, why string, until int64, ended any) error {
	_, err := t.ExecContext(ctx, `INSERT INTO deliveries (id, lane, target, peer, bot, session, kind, author, handle, name, origin, reply_to,
		hops, category, message, text, digest, status, reason, error, wait_until, created_at, updated_at, ended_at, fan, link, via, bearer)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, mail.ID, mail.lane(), mail.Target, mail.Peer,
		mail.Bot, mail.Session, mail.Author.Kind, mail.Author.Profile, mail.Author.Handle, mail.Author.Name, mail.Author.Origin,
		mail.Author.Session, mail.Author.Hops, mail.Category, mail.Message, mail.Text, mail.digest(), status, reason, why, until, t.stamp(),
		t.stamp(), ended, mail.Fan, mail.Link, mail.Author.Via, mail.Author.Bearer)
	return err
}

// guarded reports whether the loop guard applies to this local bot delivery.
func guarded(mail Mail, guard Guard) bool {
	return guard.On && mail.Target != "" && (mail.Author.Kind == FromBot || mail.Author.Kind == FromPeer) &&
		(mail.Category == Message || mail.Category == Answer)
}

// guard checks active cooldowns and rate limits for target, starting a pause if the window limit is exceeded.
func (t *tx) guard(ctx context.Context, target string, guard Guard) (string, error) {
	var until int64
	err := t.QueryRowContext(ctx, `SELECT until FROM pauses WHERE target = ?`, target).Scan(&until)
	switch {
	case err == nil && until > t.stamp():
		return "Loop guard is rejecting bot messages until " + time.UnixMilli(until).Format("15:04") + ". Try again after that.", nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	var counted int
	err = t.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE target = ? AND kind IN (?, ?) AND category IN (?, ?)
		AND created_at > ? AND NOT (status = ? AND reason = ?)`, target, FromBot, FromPeer, Message, Answer,
		t.now.Add(-guard.Window).UnixMilli(), Refused, Looping).Scan(&counted)
	if err != nil {
		return "", err
	}
	if counted < max(guard.Most, 1) {
		return "", nil
	}
	resume := t.now.Add(guard.Pause)
	if _, err := t.ExecContext(ctx, `INSERT INTO pauses (target, until, at) VALUES (?, ?, ?)
		ON CONFLICT (target) DO UPDATE SET until = excluded.until, at = excluded.at`, target, resume.UnixMilli(), t.stamp()); err != nil {
		return "", err
	}
	return "Bot messages exceeded the loop guard limit, so bot messages are paused until " + resume.Format("15:04") +
		". Try again later or adjust instructions in its Bot Session.", nil
}

// Delivery returns the delivery for id, or ErrNoDelivery if not found.
func (s *Store) Delivery(ctx context.Context, id string) (Delivery, error) {
	var found Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = fetch(ctx, q, id)
		return err
	})
	return found, err
}

// List returns deliveries matching filter, ordered newest first.
func (s *Store) List(ctx context.Context, filter Filter) ([]Delivery, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = pageDefault
	}
	limit = min(limit, pageLimit)
	var where []string
	var args []any
	if filter.Profile != "" {
		if filter.With != "" {
			clause := `(target = ? AND author = ?) OR (target = ? AND author = ?)`
			args = append(args, filter.Profile, filter.With, filter.With, filter.Profile)
			if filter.Bearer != "" {
				clause += ` OR (target = ? AND bearer = ?)`
				args = append(args, filter.With, filter.Bearer)
			}
			where = append(where, `(`+clause+`)`)
		} else if filter.Link != "" {
			where = append(where, `((author = ? AND link = ? AND bot = ?) OR (target = ? AND kind = ? AND via = ? AND handle = ?))`)
			args = append(args, filter.Profile, filter.Link, filter.Bot, filter.Profile, FromPeer, filter.Link, filter.Bot)
		} else if filter.Peer != "" {
			where = append(where, `((author = ? AND peer = ? AND bot = ?) OR (target = ? AND kind = ? AND origin = ? AND handle = ?))`)
			args = append(args, filter.Profile, filter.Peer, filter.Bot, filter.Profile, FromPeer, filter.Peer, filter.Bot)
		} else {
			clause := `target = ? OR (author = ? AND kind IN (?, ?))`
			args = append(args, filter.Profile, filter.Profile, FromBot, FromPerson)
			if filter.Bearer != "" {
				clause += ` OR bearer = ?`
				args = append(args, filter.Bearer)
			}
			where = append(where, `(`+clause+`)`)
		}
	}
	if len(filter.Statuses) > 0 {
		where = append(where, `status IN (`+marks(len(filter.Statuses))+`)`)
		for _, status := range filter.Statuses {
			args = append(args, status)
		}
	}
	if !filter.Before.IsZero() {
		where = append(where, `created_at < ?`)
		args = append(args, filter.Before.UnixMilli())
	}
	query := `SELECT ` + columns + ` FROM deliveries`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = gather(q.QueryContext(ctx, query, args...))
		return err
	})
	return out, err
}

// Standing returns queue counts, active cooldown time, and the latest delivery for profile.
func (s *Store) Standing(ctx context.Context, profile string) (Standing, error) {
	var out Standing
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = Standing{}
		rows, err := q.QueryContext(ctx, `SELECT status, COUNT(*) FROM deliveries WHERE lane = ? AND status IN (?, ?) GROUP BY status`,
			profile, Queued, Running)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var status string
			var n int
			if err := rows.Scan(&status, &n); err != nil {
				return err
			}
			if status == Queued {
				out.Queued = n
			} else {
				out.Running = n
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var until int64
		err = q.QueryRowContext(ctx, `SELECT until FROM pauses WHERE target = ?`, profile).Scan(&until)
		switch {
		case err == nil && until > time.Now().UnixMilli():
			out.Paused = time.UnixMilli(until)
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		last, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM deliveries WHERE target = ? OR (author = ? AND kind IN (?, ?))
			ORDER BY created_at DESC, rowid DESC LIMIT 1`, profile, profile, FromBot, FromPerson))
		switch {
		case err == nil:
			out.Last = &last
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		return nil
	})
	return out, err
}

// Unpause clears any active loop guard cooldown for profile and reports whether one was active.
func (s *Store) Unpause(ctx context.Context, profile string) (bool, error) {
	var lifted bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		lifted, err = one(t.ExecContext(ctx, `DELETE FROM pauses WHERE target = ? AND until > ?`, profile, t.stamp()))
		return err
	})
	return lifted, err
}

// Unsent records an unconfirmed message ID as refused/not_sent, or returns the existing delivery if already admitted with matching payload.
func (s *Store) Unsent(ctx context.Context, mail Mail) (Delivery, error) {
	return s.Withhold(ctx, mail, NotSent, "The sender marked this message as not sent, so it was not delivered.")
}

// Withhold records mail as refused for reason without delivering it, or returns the existing delivery if one was already admitted with a
// matching payload.
func (s *Store) Withhold(ctx context.Context, mail Mail, reason, why string) (Delivery, error) {
	if err := mail.check(); err != nil {
		return Delivery{}, err
	}
	var kept Delivery
	err := s.write(ctx, func(t *tx) error {
		found, err := fetch(ctx, t, mail.ID)
		switch {
		case err == nil:
			var digest string
			if err := t.QueryRowContext(ctx, `SELECT digest FROM deliveries WHERE id = ?`, mail.ID).Scan(&digest); err != nil {
				return err
			}
			if digest != mail.digest() {
				return ErrTaken
			}
			kept = found
			return nil
		case !errors.Is(err, ErrNoDelivery):
			return err
		}
		if err := t.insert(ctx, mail, Refused, reason, why, 0, t.stamp()); err != nil {
			return err
		}
		kept, err = fetch(ctx, t, mail.ID)
		return err
	})
	return kept, err
}

// Sent returns the messages bot sent to local teammates that are still unsettled, plus those that failed, were refused, cancelled, or
// left unknown since the given time, newest change first.
func (s *Store) Sent(ctx context.Context, bot string, since time.Time) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries WHERE author = ? AND kind = ? AND target <> '' AND
			category = ? AND (status IN (?, ?) OR (status IN (?, ?, ?, ?) AND updated_at >= ?)) ORDER BY updated_at DESC, rowid DESC
			LIMIT ?`, bot, FromBot, Message, Queued, Running, Failed, Refused, Cancelled, Ambiguous, since.UnixMilli(), pageLimit))
		return err
	})
	return out, err
}

// Answering returns the delivery whose reply is running in the Bot Session of the local profile target, and false when none is.
func (s *Store) Answering(ctx context.Context, target string) (Delivery, bool, error) {
	var found Delivery
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM deliveries WHERE lane = ? AND status = ? AND run <> ''
			ORDER BY started_at DESC, rowid DESC LIMIT 1`, target, Running))
		ok = err == nil
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return found, ok, err
}

// Pending returns the number of queued or running messages sent from profile to peer.
func (s *Store) Pending(ctx context.Context, profile, peer string) (int, error) {
	var n int
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE author = ? AND peer = ? AND status IN (?, ?)`, profile, peer,
			Queued, Running).Scan(&n)
	})
	return n, err
}

// Kin records the remote icebath instance ID reported by a peer for profile.
func (s *Store) Kin(ctx context.Context, profile, peer, icebath string) error {
	if icebath == "" {
		return nil
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT INTO icebaths (profile, peer, icebath, at) VALUES (?, ?, ?, ?)
			ON CONFLICT (profile, peer) DO UPDATE SET icebath = excluded.icebath, at = excluded.at`, profile, peer, icebath, t.stamp())
		return err
	})
}

// Kinsman looks up the peer name associated with a remote icebath instance ID.
func (s *Store) Kinsman(ctx context.Context, profile, icebath string) (string, bool, error) {
	var peer string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT peer FROM icebaths WHERE profile = ? AND icebath = ? ORDER BY at DESC LIMIT 1`, profile,
			icebath).Scan(&peer)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return peer, err == nil, err
}
