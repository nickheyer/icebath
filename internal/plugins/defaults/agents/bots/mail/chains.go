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

// ChainGuard configures loop and hop limits for a bot's exchanges.
type ChainGuard struct {
	// Enables exchange hop counting and deduplication.
	On bool
	// Maximum messages permitted in a single bot-to-bot exchange.
	Hops int
	// Whether replies back to the triggering bot expect a further reply.
	Replies bool
	// Inactivity duration after which an exchange resets.
	Stale time.Duration
}

// ChainGuardOf builds a ChainGuard from profile config.
func ChainGuardOf(cfg *config.Config) ChainGuard {
	return ChainGuard{On: cfg.GetBool(botsconfig.LoopGuard), Hops: cfg.GetInt(botsconfig.LoopHops), Replies: cfg.GetBool(botsconfig.LoopReplies),
		Stale: cfg.GetDuration(botsconfig.LoopPause)}
}

// ChainStart records the trigger metadata for a relay-dispatched turn.
type ChainStart struct {
	// Trigger kind: FromBot (local or peer bot), Answer (delivery result/answer), or FromPerson (user or job, resets the exchange).
	Kind string `json:"kind"`
	// Author attached to the turn's runner invocation.
	Author tools.Author `json:"author"`
	// True when the triggering message is marked no-reply.
	Quiet bool `json:"quiet,omitempty"`
}

// Chain tracks the active bot-to-bot exchange state for a bot.
type Chain struct {
	// Current hop count of the turn (0 if not bot-triggered) and highest hop sent in this exchange.
	Hops, Sent int
	// Author ID of the no-reply bot message that started the turn, if any.
	Quiet string
	// Active turn ID and the triggering bot author ID (empty for answers, users, or jobs).
	Turn, From string
	// Pending ChainStart passed by the relay before the turn's first message or completion.
	Waiting *ChainStart
	// Timestamps when Waiting was queued and when the exchange last advanced.
	Handed, Updated time.Time
}

// Admission describes which recipients a bot message call may target.
type Admission struct {
	// Refusal reason if the entire call is blocked.
	Refusal string
	// Hop number assigned to this call (0 if disabled or refused).
	Hop int
	// Per-recipient refusal reasons.
	Refused map[string]string
	// Recipients that should receive no-reply messages.
	Quiet map[string]bool
	// Message digests reserved per admitted recipient until Release is called.
	Asks map[string]string
	// Bot profile, turn ID, and prior Sent hop count for rollback via Release.
	Bot, Turn string
	Prior     int
}

// Hops returns the hop count for outgoing messages, or 0 on the first hop.
func (a Admission) Hops() int {
	if a.Hop > 1 {
		return a.Hop
	}
	return 0
}

// Chains persists per-bot exchange hop counts and duplicate-message tracking in the shared database across restarts.
type Chains struct {
	store *Store
}

// Chains returns a handle for managing bot exchange chains in the store.
func (s *Store) Chains() Chains {
	return Chains{store: s}
}

// Started records a pending turn start for bot until its first message or Ran arrives.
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

// Ran finalizes a pending turn start after the run finishes, applying it if the turn ran and was not already entered.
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

// Woke advances the exchange chain for a turn triggered by an internal wakeup notice rather than a user message.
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

// Admit checks exchange hop limits, no-reply rules, and duplicate messages for a bot message tool call.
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
			out.Refusal = fmt.Sprintf("This bot exchange has reached its limit of %s (Exchange length under Bots in /settings), "+
				"so nothing was sent. Do not retry. Finish your reply and summarize the current status for your user.",
				strs.Count(limit, "message"))
			return t.keep(ctx, bot, chain)
		}
		out = Admission{Hop: hop, Refused: map[string]string{}, Quiet: map[string]bool{}, Asks: map[string]string{}, Bot: bot, Turn: turn,
			Prior: chain.Sent}
		for _, recipient := range recipients {
			replying := chain.From != "" && recipient == chain.From
			if replying && chain.Quiet == chain.From {
				out.Refused[recipient] = "That bot sent a no-reply message, ending this exchange. Do not message it again in this turn; " +
					"report what you learned to your user instead."
				continue
			}
			if asking {
				repeated, err := t.asked(ctx, bot, recipient, digest)
				if err != nil {
					return err
				}
				if repeated {
					out.Refused[recipient] = "You already sent this exact message to that bot in this exchange, so it was skipped. " +
						"Wait for a reply or send different content."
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

// Release rolls back the duplicate-message reservation for an unsent recipient, and reverts Sent if all recipients failed.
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

// enter records the start of a new turn in the chain, matching any pending ChainStart or inferring the trigger kind from author.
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

// apply updates exchange counters and no-reply state for a turn start, resetting first if the exchange is stale.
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

// reset clears hop counters, quiet markers, and ask digests for bot while keeping Turn and Waiting.
func (t *tx) reset(ctx context.Context, bot string, c *Chain) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot = ?`, bot); err != nil {
		return err
	}
	c.Hops, c.Sent, c.Quiet, c.From, c.Updated = 0, 0, "", "", time.Time{}
	return nil
}

// asked reports whether digest was already sent to recipient in the current exchange.
func (t *tx) asked(ctx context.Context, bot, recipient, digest string) (bool, error) {
	var n int
	err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM chain_asks WHERE bot = ? AND recipient = ? AND digest = ?`, bot, recipient,
		digest).Scan(&n)
	return n > 0, err
}

// chain loads the Chain record for bot, returning a zero value if absent and ignoring corrupt Waiting JSON.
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

// keep upserts the Chain record for bot.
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

// rekeyChains updates chain rows, ask rows, and bot author references after a profile rename.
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

// dropChains deletes chain and ask records for a deleted profile.
func (t *tx) dropChains(ctx context.Context, profile string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chains WHERE bot = ?`, profile); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot = ?`, profile)
	return err
}

// pruneChains removes expired chains and orphaned ask records.
func (t *tx) pruneChains(ctx context.Context) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM chains WHERE max(updated_at, handed_at) < ?`, t.now.Add(-Kept).UnixMilli()); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM chain_asks WHERE bot NOT IN (SELECT bot FROM chains)`)
	return err
}
