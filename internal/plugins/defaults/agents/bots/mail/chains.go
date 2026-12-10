package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the chains of a bot are kept, as the settings of its profile say
type ChainGuard struct {
	// The loop guard is on, which keeps them. While it is off every message goes as it is and nothing is counted
	On bool
	// Most messages of one exchange between bots
	Hops int
	// A reply to the bot whose message started the turn expects an answer
	Replies bool
	// How long an exchange with no message in it lasts
	Stale time.Duration
}

// How the chains of the bot of the profile of the settings are kept
func ChainGuardOf(cfg *config.Config) ChainGuard {
	return ChainGuard{On: cfg.GetBool(botsconfig.LoopGuard), Hops: cfg.GetInt(botsconfig.LoopHops), Replies: cfg.GetBool(botsconfig.LoopReplies),
		Stale: cfg.GetDuration(botsconfig.LoopPause)}
}

// What started a turn the relay hands a bot
type ChainStart struct {
	// FromBot for a message of a bot, of this icebath or another. Answer for what came of a message the bot sent, or for the result or the
	// failure of a run. FromPerson for a message of a person or a job, which ends the exchange
	Kind string `json:"kind"`
	// Author the run of the turn carries, which the turn names again as it sends its first message
	Author tools.Author `json:"author"`
	// The message is marked as needing no answer
	Quiet bool `json:"quiet,omitempty"`
}

// The exchange between bots a bot is in, as its chain keeps it
type Chain struct {
	// Message of the exchange the bot's turn runs at, 0 for a turn no bot's message started, and the last message the bot sent in it
	Hops, Sent int
	// Id of the bot whose message that needs no answer started the turn, empty when none did
	Quiet string
	// Turn whose messages count on the chain now, and the id of the bot whose message started it, empty for one an answer, a person or a
	// job started
	Turn, From string
	// Start of the turn the relay handed the bot last, which the first message of that turn or the end of its run takes up. nil while none
	// waits
	Waiting *ChainStart
	// When that turn was handed over, and when the exchange last moved
	Handed, Updated time.Time
}

// What one call of the message tool may send, as the chain of the bot that makes it judges
type Admission struct {
	// Why the whole call is refused, with nothing sent. Empty when it is not
	Refusal string
	// Message of the exchange the call is, shared by every recipient of the call. 0 while the chain is off or when the call is refused
	Hop int
	// Why each recipient refused alone is
	Refused map[string]string
	// Recipients whose message is a reply that needs no answer
	Quiet map[string]bool
	// Digest of the message each recipient let in reserves in the chain, until Release hands it back
	Asks map[string]string
	// Bot whose chain judged the call, the turn it was made in, and the last message the bot sent in the exchange before it
	Bot, Turn string
	Prior     int
}

// Hops the messages of the call carry: the hop, and 0 for the first message of an exchange, which a message carrying none is taken for
func (a Admission) Hops() int {
	if a.Hop > 1 {
		return a.Hop
	}
	return 0
}

// The chains of the bots, one a bot, in the file of the bots: how far the exchange between bots each is in went and what it asked in it,
// so two bots stop messaging each other once the exchange is long enough or goes in circles. A person's or a job's message ends the
// exchange. Kept in the file rather than in memory, so a restart never hands an exchange a fresh count
type Chains struct {
	store *Store
}

// The chains of the bots the store keeps
func (s *Store) Chains() Chains {
	return Chains{store: s}
}

// Tells the chain of the bot that the relay hands it a turn the start says began it. The start waits for the first message of that turn,
// or for Ran once its run is over, as a person's turn may still run ahead of it. A start still waiting from the turn handed over before,
// whose end was not told, is taken up first as one that ran. Nothing changes while the guard is off
func (c Chains) Started(ctx context.Context, bot string, start ChainStart, guard ChainGuard) error {
	if !guard.On {
		return nil
	}
	return c.store.write(ctx, func(t *tx) error {
		chain, err := t.chain(ctx, bot)
		if err != nil {
			return err
		}
		if chain.Waiting != nil {
			if err := t.apply(ctx, bot, &chain, *chain.Waiting, chain.Handed, guard); err != nil {
				return err
			}
		}
		waiting := start
		chain.Waiting, chain.Handed = &waiting, t.now
		return t.keep(ctx, bot, chain)
	})
}

// Tells the chain of the bot that the run of the turn the relay handed it last is over: turn is the id of the turn that ran, empty when
// none did. A start no message of that turn took up is taken up now, and dropped for a turn that never ran or that sent as a turn of
// another author. Nothing changes while the guard is off
func (c Chains) Ran(ctx context.Context, bot, turn string, guard ChainGuard) error {
	if !guard.On {
		return nil
	}
	return c.store.write(ctx, func(t *tx) error {
		chain, err := t.chain(ctx, bot)
		if err != nil || chain.Waiting == nil {
			return err
		}
		start := *chain.Waiting
		chain.Waiting = nil
		if turn != "" && turn != chain.Turn {
			if err := t.apply(ctx, bot, &chain, start, chain.Handed, guard); err != nil {
				return err
			}
			chain.Turn = turn
		}
		return t.keep(ctx, bot, chain)
	})
}

// Takes the turn into the chain of the bot at its first message as one that answers a notice icebath sent itself, such as the end of a
// background process or of a delegation: nobody wrote it, so the exchange goes on rather than ending as a person's message ends it, one
// message past the last the bot sent when it sent one since its turn began. A turn the chain counts already, and a start that waits for
// a turn of its own, are left as they are. Nothing changes while the guard is off
func (c Chains) Woke(ctx context.Context, bot, turn string, guard ChainGuard) error {
	if !guard.On || turn == "" {
		return nil
	}
	return c.store.write(ctx, func(t *tx) error {
		chain, err := t.chain(ctx, bot)
		if err != nil || turn == chain.Turn {
			return err
		}
		if err := t.apply(ctx, bot, &chain, ChainStart{Kind: Answer}, t.now, guard); err != nil {
			return err
		}
		chain.Turn = turn
		return t.keep(ctx, bot, chain)
	})
}

// Judges one call of the message tool the bot makes in the turn of the author, sending the body to each recipient, named by the author id
// a turn its message starts there carries. The first message of a turn takes the turn into the chain: as the start the relay handed it
// with, as a bot's turn, or as a person's or a job's, which starts a new exchange. In a bot's turn the call is one message more, its
// recipients sharing it, and it is refused whole once that is past the most messages of an exchange. A recipient is refused when it is
// the bot whose message that needs no answer started the turn, or in a bot's turn when the exchange sent it the same body before, white
// space aside. Every other recipient reserves its ask, and a reply to the bot whose message started the turn needs no answer unless
// replies expect one. Nothing is judged while the guard is off
func (c Chains) Admit(ctx context.Context, bot string, recipients []string, body, turn string, author tools.Author,
	guard ChainGuard) (Admission, error) {
	if !guard.On {
		return Admission{}, nil
	}
	digest := mint([]byte(strings.Join(strings.Fields(body), " ")))
	limit := max(guard.Hops, 1)
	var out Admission
	err := c.store.write(ctx, func(t *tx) error {
		out = Admission{}
		chain, err := t.chain(ctx, bot)
		if err != nil {
			return err
		}
		if turn == "" || turn != chain.Turn {
			if err := t.enter(ctx, bot, &chain, turn, author, guard); err != nil {
				return err
			}
		}
		asking := chain.Hops > 0
		hop := 1
		if asking {
			hop = chain.Sent + 1
		}
		if hop > limit {
			out.Refusal = fmt.Sprintf("This exchange between bots already reached its limit of %s, set by Exchange length under Bots "+
				"in /settings, so nothing was sent. Do not retry: finish your reply and tell your user where it stands.",
				strs.Count(limit, "message"))
			return t.keep(ctx, bot, chain)
		}
		out = Admission{Hop: hop, Refused: map[string]string{}, Quiet: map[string]bool{}, Asks: map[string]string{}, Bot: bot, Turn: turn,
			Prior: chain.Sent}
		for _, recipient := range recipients {
			replying := chain.From != "" && recipient == chain.From
			if replying && chain.Quiet == chain.From {
				out.Refused[recipient] = "That bot sent you a message that needs no answer, so this exchange is over. Do not message it " +
					"again in this turn. Tell your user what you learned instead."
				continue
			}
			if asking {
				repeated, err := t.asked(ctx, bot, recipient, digest)
				if err != nil {
					return err
				}
				if repeated {
					out.Refused[recipient] = "You already sent this exact message to that bot in this exchange, so it was not sent " +
						"again. Wait for its answer or say something new."
					continue
				}
			}
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO chain_asks (bot, recipient, digest) VALUES (?, ?, ?)`, bot, recipient,
				digest); err != nil {
				return err
			}
			out.Asks[recipient] = digest
			if replying && !guard.Replies {
				out.Quiet[recipient] = true
			}
		}
		if len(out.Asks) > 0 {
			chain.Sent = max(chain.Sent, hop)
		}
		chain.Updated = t.now
		return t.keep(ctx, bot, chain)
	})
	return out, err
}

// Hands back what the call reserved for the recipient its message never reached: its ask, and once no recipient of the call is left
// reserved, the message of the exchange the call was, so sending it again is neither a repeat nor one message more
func (c Chains) Release(ctx context.Context, a Admission, recipient string) error {
	digest, ok := a.Asks[recipient]
	if !ok || a.Bot == "" {
		return nil
	}
	last := len(a.Asks) == 1
	err := c.store.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot = ? AND recipient = ? AND digest = ?`, a.Bot, recipient,
			digest); err != nil {
			return err
		}
		if !last {
			return nil
		}
		_, err := t.ExecContext(ctx, `UPDATE chains SET sent = ? WHERE bot = ? AND sent = ? AND turn = ?`, a.Prior, a.Bot, a.Hop, a.Turn)
		return err
	})
	if err == nil {
		delete(a.Asks, recipient)
	}
	return err
}

// Takes the turn into the chain of the bot at its first message: as the start the relay handed the turn with when the author is the one
// that start names, as a bot's turn the relay said nothing of when the author is a bot, or else as a person's or a job's turn, which ends
// the exchange and starts a new one with it. The start of a turn handed over meanwhile keeps waiting for its own turn
func (t *tx) enter(ctx context.Context, bot string, c *Chain, turn string, author tools.Author, guard ChainGuard) error {
	start, at := ChainStart{Kind: FromPerson, Author: author}, t.now
	switch {
	case c.Waiting != nil && c.Waiting.Author.ID != "" && c.Waiting.Author.ID == author.ID && c.Waiting.Author.Bot == author.Bot:
		start, at = *c.Waiting, c.Handed
		c.Waiting = nil
	case author.Bot:
		start.Kind = FromBot
	}
	if err := t.apply(ctx, bot, c, start, at, guard); err != nil {
		return err
	}
	c.Turn = turn
	return nil
}

// Takes up the start of a turn of the bot, begun at the time given, after an exchange that did not move for as long as one lasts is over.
// A bot's message runs the exchange one message on, or on to the message its author says it is when that is further, and marks its
// author when it needs no answer. An answer runs it one message past the last the bot sent, when the bot sent one since its turn began.
// A message of a person or a job ends it
func (t *tx) apply(ctx context.Context, bot string, c *Chain, start ChainStart, at time.Time, guard ChainGuard) error {
	if guard.Stale > 0 && !c.Updated.IsZero() && at.Sub(c.Updated) > guard.Stale {
		if err := t.reset(ctx, bot, c); err != nil {
			return err
		}
	}
	c.From = ""
	switch start.Kind {
	case FromBot:
		told := start.Author.Hops
		if told < 0 || told > tools.MaxHops {
			told = 0
		}
		c.Hops = max(c.Hops+1, told)
		c.Sent = max(c.Sent, c.Hops)
		c.Quiet = ""
		if start.Quiet {
			c.Quiet = start.Author.ID
		}
		c.From = start.Author.ID
	case Answer:
		if c.Sent > c.Hops {
			c.Sent++
			c.Hops = c.Sent
		}
		c.Quiet = ""
	default:
		return t.reset(ctx, bot, c)
	}
	if at.After(c.Updated) {
		c.Updated = at
	}
	return nil
}

// Ends the exchange the chain of the bot is in: its counts, its mark and its asks gone. The turn it counts and the start that waits stay
func (t *tx) reset(ctx context.Context, bot string, c *Chain) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot = ?`, bot); err != nil {
		return err
	}
	c.Hops, c.Sent, c.Quiet, c.From, c.Updated = 0, 0, "", "", time.Time{}
	return nil
}

// Whether the exchange of the bot asked the recipient the message of the digest
func (t *tx) asked(ctx context.Context, bot, recipient, digest string) (bool, error) {
	var n int
	err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM chain_asks WHERE bot = ? AND recipient = ? AND digest = ?`, bot, recipient,
		digest).Scan(&n)
	return n > 0, err
}

// The chain of the bot as the transaction sees it, that of no exchange when the bot has none. A start kept unreadable waits no more
func (t *tx) chain(ctx context.Context, bot string) (Chain, error) {
	var c Chain
	var waiting string
	var handed, updated sql.NullInt64
	err := t.QueryRowContext(ctx, `SELECT hops, sent, quiet, turn, author, waiting, handed_at, updated_at FROM chains WHERE bot = ?`, bot).
		Scan(&c.Hops, &c.Sent, &c.Quiet, &c.Turn, &c.From, &waiting, &handed, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Chain{}, nil
	case err != nil:
		return Chain{}, err
	}
	c.Handed, c.Updated = moment(handed), moment(updated)
	if waiting != "" {
		var start ChainStart
		if json.Unmarshal([]byte(waiting), &start) == nil {
			c.Waiting = &start
		}
	}
	return c, nil
}

// Writes the chain of the bot as it stands
func (t *tx) keep(ctx context.Context, bot string, c Chain) error {
	waiting := ""
	if c.Waiting != nil {
		encoded, err := json.Marshal(c.Waiting)
		if err != nil {
			return err
		}
		waiting = string(encoded)
	}
	_, err := t.ExecContext(ctx, `INSERT INTO chains (bot, hops, sent, quiet, turn, author, waiting, handed_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (bot) DO UPDATE SET hops = excluded.hops, sent = excluded.sent,
		quiet = excluded.quiet, turn = excluded.turn, author = excluded.author, waiting = excluded.waiting, handed_at = excluded.handed_at,
		updated_at = excluded.updated_at`, bot, c.Hops, c.Sent, c.Quiet, c.Turn, c.From, waiting, millis(c.Handed), millis(c.Updated))
	return err
}

// Gives the new name of a renamed profile to the chain of its bot, and to the asks and the marks of every chain that name its bot
func (t *tx) rekeyChains(ctx context.Context, old, renamed string) error {
	if _, err := t.ExecContext(ctx, `UPDATE OR REPLACE chains SET bot = ? WHERE bot = ?`, renamed, old); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE OR REPLACE chain_asks SET bot = ? WHERE bot = ?`, renamed, old); err != nil {
		return err
	}
	before, after := tools.BotID(old, ""), tools.BotID(renamed, "")
	if _, err := t.ExecContext(ctx, `UPDATE OR REPLACE chain_asks SET recipient = ? WHERE recipient = ?`, after, before); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE chains SET quiet = ? WHERE quiet = ?`, after, before); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `UPDATE chains SET author = ? WHERE author = ?`, after, before)
	return err
}

// Removes the chain of the bot of a deleted profile, with its asks
func (t *tx) dropChains(ctx context.Context, profile string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chains WHERE bot = ?`, profile); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot = ?`, profile)
	return err
}

// Removes the chains of the bots that neither sent nor were handed a turn for as long as a delivery is kept, with their asks
func (t *tx) pruneChains(ctx context.Context) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chains WHERE max(updated_at, handed_at) < ?`, t.now.Add(-Kept).UnixMilli()); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot NOT IN (SELECT bot FROM chains)`)
	return err
}
