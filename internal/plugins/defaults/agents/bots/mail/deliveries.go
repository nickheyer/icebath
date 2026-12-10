package mail

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Most deliveries one list gives, and as many as it gives when it names none
const (
	pageLimit   = 500
	pageDefault = 100
)

// Columns of a delivery in the order scan reads them
const columns = `id, target, peer, bot, session, kind, author, handle, name, origin, reply_to, hops, category, message, text, status,
	reason, error, reply, silent, tries, cuts, run, process, expires_at, stop, wait_until, answered, created_at, updated_at, started_at, ended_at`

// Reads one delivery from a row of columns
func scan(row scanner) (Delivery, error) {
	var d Delivery
	var silent int
	var expires, until, created, updated, started, ended sql.NullInt64
	err := row.Scan(&d.ID, &d.Target, &d.Peer, &d.Bot, &d.Session, &d.Author.Kind, &d.Author.Profile, &d.Author.Handle, &d.Author.Name,
		&d.Author.Origin, &d.Author.Session, &d.Author.Hops, &d.Category, &d.Message, &d.Text, &d.Status, &d.Reason, &d.Error, &d.Reply,
		&silent, &d.Tries, &d.Cuts, &d.Run, &d.Process, &expires, &d.Stop, &until, &d.Answered, &created, &updated, &started, &ended)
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

// The delivery of the id as the query sees it. ErrNoDelivery when there is none
func fetch(ctx context.Context, q sqlitex.Querier, id string) (Delivery, error) {
	d, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM deliveries WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Delivery{}, ErrNoDelivery
	}
	return d, err
}

// Deliveries a query gives, read whole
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

// What is wrong with a delivery as it is admitted, nil when nothing is
func (m Mail) check() error {
	switch {
	case !Shaped(m.ID):
		return refuse(causeInvalid, "A message id is 32 to 64 lower case hex digits.")
	case m.Target == "" && (m.Peer == "" || m.Bot == ""):
		return refuse(causeInvalid, "A message needs a target: a local bot or a peer bot.")
	case m.Target != "" && m.Peer != "":
		return refuse(causeInvalid, "A message goes to either a local bot or a peer bot, never both.")
	case strings.TrimSpace(m.Message) == "" || strings.TrimSpace(m.Text) == "":
		return refuse(causeInvalid, "A message has something to say.")
	case len(m.Text) > MaxText || len(m.Message) > MaxText:
		return refuse(causeInvalid, "A message is 1 MiB at most. Share larger content as a file and send its path.")
	case (m.Author.Kind == FromBot || m.Author.Kind == FromPeer) && m.Category == Message &&
		utf8.RuneCountInString(m.Message) > MaxMessage:
		return refuse(causeInvalid, "A bot message has %d characters at most. Send the essentials, and share larger content as a "+
			"file with its path.", MaxMessage)
	}
	switch m.Author.Kind {
	case FromBot, FromPerson, FromJob, FromPeer:
	default:
		return refuse(causeInvalid, "A message needs a sender: a bot, a user, a job or a peer bot.")
	}
	switch m.Category {
	case Message, Result, Failure, Answer, Note:
	default:
		return refuse(causeInvalid, "A message is a message, the result of a run, its failure, or an answer.")
	}
	return nil
}

// Admits the delivery under its id, which a sender that got no answer sends again: the one kept already when the id came with the same
// payload, replayed, and ErrTaken for another. A message of a bot into a Bot Session whose loop guard refuses them now is kept as refused,
// and one that brings more messages of bots within the window than the guard lets in pauses that Bot Session and is refused too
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

// Admits the delivery within the transaction, as Admit does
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
	_, err = t.ExecContext(ctx, `INSERT INTO deliveries (id, lane, target, peer, bot, session, kind, author, handle, name, origin, reply_to,
		hops, category, message, text, digest, status, reason, error, wait_until, created_at, updated_at, ended_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, mail.ID, mail.lane(), mail.Target, mail.Peer, mail.Bot,
		mail.Session, mail.Author.Kind, mail.Author.Profile, mail.Author.Handle, mail.Author.Name, mail.Author.Origin, mail.Author.Session,
		mail.Author.Hops, mail.Category, mail.Message, mail.Text, mail.digest(), status, reason, why, until, t.stamp(), t.stamp(), ended)
	if err != nil {
		return Delivery{}, false, err
	}
	kept, err := fetch(ctx, t, mail.ID)
	return kept, false, err
}

// Whether the loop guard of the Bot Session counts the delivery: a message or an answer of a bot, of this icebath or another, into a Bot
// Session of this icebath whose guard is on
func guarded(mail Mail, guard Guard) bool {
	return guard.On && mail.Target != "" && (mail.Author.Kind == FromBot || mail.Author.Kind == FromPeer) &&
		(mail.Category == Message || mail.Category == Answer)
}

// Why the loop guard of the Bot Session of the target refuses one more message of a bot now, empty when it lets it in: a pause holds, or
// this one brings more messages of bots within the window than the guard lets in, which starts the pause
func (t *tx) guard(ctx context.Context, target string, guard Guard) (string, error) {
	var until int64
	err := t.QueryRowContext(ctx, `SELECT until FROM pauses WHERE target = ?`, target).Scan(&until)
	switch {
	case err == nil && until > t.stamp():
		return "Bots kept messaging this bot back and forth, so its loop guard is refusing messages from bots until " +
			time.UnixMilli(until).Format("15:04") + ". Send it again after that.", nil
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
	return "Bots sent this bot more messages than its loop guard allows, so it is refusing messages from bots until " + resume.Format("15:04") +
		". Send it again after that, or say what the bots should do in its Bot Session.", nil
}

// The delivery of the id as it stands. ErrNoDelivery when there is none
func (s *Store) Delivery(ctx context.Context, id string) (Delivery, error) {
	var found Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = fetch(ctx, q, id)
		return err
	})
	return found, err
}

// Deliveries the filter names, the newest first
func (s *Store) List(ctx context.Context, filter Filter) ([]Delivery, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = pageDefault
	}
	limit = min(limit, pageLimit)
	var where []string
	var args []any
	if filter.Profile != "" {
		if filter.Peer != "" {
			where = append(where, `((author = ? AND peer = ? AND bot = ?) OR (target = ? AND kind = ? AND origin = ? AND handle = ?))`)
			args = append(args, filter.Profile, filter.Peer, filter.Bot, filter.Profile, FromPeer, filter.Peer, filter.Bot)
		} else {
			where = append(where, `(target = ? OR (author = ? AND kind IN (?, ?)))`)
			args = append(args, filter.Profile, filter.Profile, FromBot, FromPerson)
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

// How the deliveries into the Bot Session of the profile stand: how many wait and are being answered, the pause of its loop guard, and the
// newest delivery sent to it or by it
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

// Lifts the pause of the loop guard of the Bot Session of the profile, so the messages of bots are let in again. Whether one held
func (s *Store) Unpause(ctx context.Context, profile string) (bool, error) {
	var lifted bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		lifted, err = one(t.ExecContext(ctx, `DELETE FROM pauses WHERE target = ? AND until > ?`, profile, t.stamp()))
		return err
	})
	return lifted, err
}

// Settles an id under which nothing was admitted as never sent, so the same id admitted later is refused rather than delivered: what a
// sender does that could not tell whether its message got through and gave up on it. The delivery as it stands when one was admitted
// under the id already. ErrTaken when it carries something else
func (s *Store) Unsent(ctx context.Context, mail Mail) (Delivery, error) {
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
		_, err = t.ExecContext(ctx, `INSERT INTO deliveries (id, lane, target, peer, bot, session, kind, author, handle, name, origin,
			reply_to, hops, category, message, text, digest, status, reason, error, created_at, updated_at, ended_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, mail.ID, mail.lane(), mail.Target, mail.Peer, mail.Bot,
			mail.Session, mail.Author.Kind, mail.Author.Profile, mail.Author.Handle, mail.Author.Name, mail.Author.Origin, mail.Author.Session,
			mail.Author.Hops, mail.Category, mail.Message, mail.Text, mail.digest(), Refused, NotSent,
			"The sender settled it as never sent, so it was not delivered.", t.stamp(), t.stamp(), t.stamp())
		if err != nil {
			return err
		}
		kept, err = fetch(ctx, t, mail.ID)
		return err
	})
	return kept, err
}

// How many messages the profile sent to the bots of the peer are on their way or being answered there
func (s *Store) Pending(ctx context.Context, profile, peer string) (int, error) {
	var n int
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE author = ? AND peer = ? AND status IN (?, ?)`, profile, peer,
			Queued, Running).Scan(&n)
	})
	return n, err
}

// Keeps the id a peer of the profile told of its icebath, which names a message that icebath sends as from that peer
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

// The peer of the profile whose icebath told the id, false when none did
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
