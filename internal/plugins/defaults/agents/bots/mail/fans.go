package mail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// FanMost is the largest number of bots one message_agent call can message together.
const FanMost = 8

// FanWait bounds how long a fan-out group waits for its members before it is answered with the ones still pending.
const FanWait = 32 * time.Minute

// joinedChars caps each member reply inside a combined answer, which Joined lowers further so the whole answer stays under MaxText.
const joinedChars = 100_000

// fanNone marks a sealed group that admitted no members, so nothing is ever answered for it.
const fanNone = "none"

// Fan opens a fan-out group for one message_agent call made by bot from session. Members join it through Mail.Fan, and Seal closes it.
func (s *Store) Fan(ctx context.Context, id, bot, session string) error {
	if !Shaped(id) || bot == "" {
		return ErrInvalid
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT INTO fans (id, bot, session, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO NOTHING`, id, bot, session, t.stamp(), t.stamp())
		return err
	})
}

// Unfan takes a delivery refused at admission out of its fan-out group: nothing reached its bot, the sender already heard so in its
// acknowledgement, and the combined answer covers only the members that may answer.
func (s *Store) Unfan(ctx context.Context, id string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE deliveries SET fan = '' WHERE id = ? AND status = ?`, id, Refused)
		return err
	})
}

// Seal closes a fan-out group to new members and answers it at once when every member already ended.
func (s *Store) Seal(ctx context.Context, id string) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE fans SET sealed = 1, updated_at = ? WHERE id = ?`, t.stamp(), id); err != nil {
			return err
		}
		return t.join(ctx, id, nil, false)
	})
}

// Overdue returns fan-out groups still unanswered after wait, including any whose sender never sealed them.
func (s *Store) Overdue(ctx context.Context, wait time.Duration) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT id FROM fans WHERE joined = '' AND created_at <= ? ORDER BY created_at`,
			time.Now().Add(-wait).UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, err
}

// Members returns the deliveries of a fan-out group in send order.
func (s *Store) Members(ctx context.Context, fan string) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = members(ctx, q, fan)
		return err
	})
	return out, err
}

// Join seals and answers a fan-out group now, reporting members that have not ended as pending in the given live target states (keyed
// by delivery ID). A group already answered is left alone, and each member still pending is answered on its own once it ends.
func (s *Store) Join(ctx context.Context, fan string, states map[string]string) error {
	return s.write(ctx, func(t *tx) error {
		return t.join(ctx, fan, states, true)
	})
}

// members reads the deliveries of fan in send order.
func members(ctx context.Context, q sqlitex.Querier, fan string) ([]Delivery, error) {
	return gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries WHERE fan = ? ORDER BY created_at, rowid`, fan))
}

// joined answers the fan-out group of delivery id when the delivery belongs to one and it was the last member to end.
func (t *tx) joined(ctx context.Context, id string) error {
	var fan string
	if err := t.QueryRowContext(ctx, `SELECT fan FROM deliveries WHERE id = ?`, id).Scan(&fan); err != nil || fan == "" {
		return err
	}
	return t.join(ctx, fan, nil, false)
}

// join inserts the combined answer of a sealed, unanswered fan-out group into its sender's session. Unless forced it waits until every
// member ended; forced, it answers with the members still pending described by states.
func (t *tx) join(ctx context.Context, fan string, states map[string]string, force bool) error {
	var bot, session, joined string
	var sealed int
	err := t.QueryRowContext(ctx, `SELECT bot, session, sealed, joined FROM fans WHERE id = ?`, fan).Scan(&bot, &session, &sealed, &joined)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case joined != "" || sealed == 0 && !force:
		return nil
	}
	found, err := members(ctx, t, fan)
	if err != nil {
		return err
	}
	answer := fanNone
	if len(found) > 0 {
		if !force && slices.ContainsFunc(found, func(d Delivery) bool { return !Ended(d.Status) }) {
			return nil
		}
		summary := Summary(found, states)
		combined := Mail{ID: Derived("fan", fan), Target: bot, Session: session, Category: Answer, Message: summary,
			Text: Joined(found, states), Author: Author{Kind: FromBot, Name: "your teammates"}}
		if err := combined.check(); err != nil {
			return err
		}
		if _, _, err := t.admit(ctx, combined, Guard{}); err != nil {
			return err
		}
		answer = combined.ID
	}
	_, err = t.ExecContext(ctx, `UPDATE fans SET sealed = 1, joined = ?, updated_at = ? WHERE id = ?`, answer, t.stamp(), fan)
	return err
}

// Outcome returns the sentence that tells a sending bot how one message ended: the bot answered, or why it never did and whether
// resending is safe. state is the target's live state for a message that has not ended.
func Outcome(d Delivery, state string) string {
	to := "@" + d.To()
	why := strings.TrimRight(strings.TrimSpace(d.Error), ".")
	switch d.Status {
	case Settled:
		if d.Silent || strings.TrimSpace(d.Reply) == "" {
			return to + " finished without replying."
		}
		return to + " answered."
	case Cancelled:
		return to + " never answered: the request was cancelled."
	case Queued, Running:
		where := map[string]string{"unreachable": "it is not reachable", "waiting_approval": "it is waiting for its own user to approve a command",
			"waiting_clarify": "it is waiting for its own user to answer a question", "paused": "it is not starting new replies right now",
			"working": "its reply is still running"}[state]
		return fmt.Sprintf("%s never answered within the wait: %s. The request is still on their side, and its answer will arrive in this "+
			"session as its own message when it ends. Tell your user, and do not resend.", to, strs.Filled(where, "it has not finished"))
	case Ambiguous:
		return fmt.Sprintf("%s never answered: whether it handled the request is unknown (%s). It may still run, so do not resend.", to,
			strs.Filled(why, "no outcome was reported"))
	case Refused:
		return fmt.Sprintf("%s never answered: %s. Nothing reached it, so you may resend.", to, strs.Filled(why, "the message was not delivered"))
	}
	return fmt.Sprintf("%s never answered: %s. Do not resend blindly.", to, strs.Filled(why, "the delivery failed"))
}

// Summary returns the lead line of a combined answer: every member's outcome sentence, answered ones first.
func Summary(found []Delivery, states map[string]string) string {
	lines := make([]string, len(found))
	for i, d := range found {
		lines[i] = Outcome(d, states[d.ID])
	}
	slices.SortStableFunc(lines, func(a, b string) int {
		return boolOrder(strings.Contains(a, " never answered")) - boolOrder(strings.Contains(b, " never answered"))
	})
	return strings.Join(lines, " ")
}

// boolOrder orders false before true.
func boolOrder(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// Joined returns the text of a combined answer delivered to the sending bot: the summary, then each reply under its bot's address.
func Joined(found []Delivery, states map[string]string) string {
	var b strings.Builder
	b.WriteString("Replies from the " + strs.Count(len(found), "bot") + " you messaged together:\n\n" + Summary(found, states))
	most := max(min(joinedChars, (MaxText-64*1024)/(4*max(len(found), 1))), 1024)
	for _, d := range found {
		if d.Status != Settled || d.Silent || strings.TrimSpace(d.Reply) == "" {
			continue
		}
		reply := strings.TrimSpace(d.Reply)
		if cut := strs.Fit(reply, most, ""); cut != reply {
			reply = cut + "\n\n[The reply was truncated here. The full reply is in the Bot Session for @" + d.To() + ".]"
		}
		b.WriteString("\n\n**@" + d.To() + "**\n" + reply)
	}
	return b.String()
}
