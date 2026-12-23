package mail

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// chainStore creates a temporary mail store for chain tests.
func chainStore(t *testing.T) *Store {
	t.Helper()
	cfg := config.New(t.TempDir())
	s := New(cfg, nil)
	t.Cleanup(func() {
		s.Close()
		cfg.Close()
	})
	return s
}

// guardOf returns an enabled ChainGuard with the specified hop limit and reply policy.
func guardOf(hops int, replies bool) ChainGuard {
	return ChainGuard{On: true, Hops: hops, Replies: replies, Stale: time.Hour}
}

// botAuthor creates a bot Author with the given ID and hop count.
func botAuthor(id string, hops int) tools.Author {
	return tools.Author{ID: id, Name: strings.TrimPrefix(id, "bot:"), Bot: true, Hops: hops}
}

// person represents a human author that resets the exchange on each message.
var person = tools.Author{ID: "user-1", Name: "Sam"}

// refusalOf returns the overall or per-recipient refusal reason for a target.
func refusalOf(a Admission, recipient string) string {
	return a.Refusal + a.Refused[recipient]
}

// chainOf returns the persisted Chain state for bot.
func chainOf(t *testing.T, s *Store, bot string) Chain {
	t.Helper()
	var c Chain
	if err := s.write(t.Context(), func(tx *tx) error {
		var err error
		c, err = tx.chain(t.Context(), bot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return c
}

// countOf returns the row count for a SQL query.
func countOf(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	n := 0
	if err := s.write(t.Context(), func(tx *tx) error {
		return tx.QueryRowContext(t.Context(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// aged shifts a chain's timestamps back by age.
func aged(t *testing.T, s *Store, bot string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age).UnixMilli()
	if err := s.write(t.Context(), func(tx *tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE chains SET updated_at = ?, handed_at = ? WHERE bot = ?`, at, at, bot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// admit invokes Chains.Admit and fails on store error.
func admit(t *testing.T, s *Store, bot string, recipients []string, body, turn string, author tools.Author, guard ChainGuard) Admission {
	t.Helper()
	a, err := s.Chains().Admit(t.Context(), bot, recipients, body, turn, author, guard)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Verify that two bots stop messaging each other once the exchange reaches the hop limit.
func TestAPingPongStopsAtTheLimitOnBothSides(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(4, true)
	var sent []int
	sender, receiver := "alpha", "beta"
	author := person
	for n := 1; n <= 8; n++ {
		a := admit(t, s, sender, []string{"bot:" + receiver}, fmt.Sprint(n), fmt.Sprintf("turn-%d", n), author, guard)
		if why := refusalOf(a, "bot:"+receiver); why != "" {
			if !strings.Contains(why, "limit of 4 messages") {
				t.Errorf("unexpected refusal: %q", why)
			}
			break
		}
		sent = append(sent, n)
		author = botAuthor("bot:"+sender, a.Hops())
		sender, receiver = receiver, sender
	}
	if fmt.Sprint(sent) != "[1 2 3 4]" {
		t.Errorf("sent sequence = %v, want [1 2 3 4]", sent)
	}
}

// Verify that turns a webhook route starts never use up a bot exchange: the route's sender is no bot, so each event's first message to
// a teammate is the first of a fresh exchange however many events came before.
func TestWebhookEventsEachStartAFreshExchange(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(2, true)
	route := tools.Author{ID: "webhook:deploys", Name: "Webhook deploys"}
	for n := 1; n <= 5; n++ {
		a := admit(t, s, "alpha", []string{"bot:beta"}, fmt.Sprint(n), fmt.Sprintf("turn-%d", n), route, guard)
		if why := refusalOf(a, "bot:beta"); why != "" || a.Hop != 1 {
			t.Fatalf("message of webhook event %d: hop %d, refusal %q; want hop 1 and no refusal", n, a.Hop, why)
		}
	}
}

// Verify that a sender cannot lower the hop counter and that each call within a turn increments hops.
func TestTheCountCannotBeLoweredAndEveryCallIsAMessageMore(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(4, true)
	var allowed []bool
	for n := range 8 {
		a := admit(t, s, "beta", []string{"bot:gamma"}, fmt.Sprintf("msg %d", n), fmt.Sprintf("turn-%d", n), botAuthor("bot:alpha", 0), guard)
		allowed = append(allowed, refusalOf(a, "bot:gamma") == "")
	}
	if fmt.Sprint(allowed) != "[true true true false false false false false]" {
		t.Errorf("spoofed hop 0 allowed = %v", allowed)
	}

	s = chainStore(t)
	guard = guardOf(2, true)
	first := admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-1", botAuthor("bot:alpha", 1), guard)
	second := admit(t, s, "beta", []string{"bot:delta"}, "two", "turn-1", botAuthor("bot:alpha", 1), guard)
	if refusalOf(first, "bot:gamma") != "" || first.Hops() != 2 {
		t.Errorf("first call = %+v", first)
	}
	if second.Refusal == "" || second.Hop != 0 || len(second.Asks) != 0 {
		t.Errorf("second call past limit = %+v", second)
	}
}

// Verify that a user turn is unrestricted and resets any active exchange.
func TestAPersonStartsANewExchange(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(1, false)
	for i, recipient := range []string{"bot:b", "bot:c", "bot:b"} {
		if a := admit(t, s, "alpha", []string{recipient}, "status?", "turn-1", person, guard); refusalOf(a, recipient) != "" || a.Hops() != 0 {
			t.Errorf("send %d in user turn = %+v", i+1, a)
		}
	}
	s = chainStore(t)
	guard = guardOf(4, true)
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "status?", "turn-1", botAuthor("bot:beta", 0), guard); refusalOf(a, "bot:gamma") != "" {
		t.Fatalf("first ask refused: %+v", a)
	}
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "  status?\n", "turn-1", botAuthor("bot:beta", 0), guard); !strings.Contains(
		refusalOf(a, "bot:gamma"), "already sent") {
		t.Errorf("duplicate ask = %+v", a)
	}
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "status?", "turn-2", person, guard); refusalOf(a, "bot:gamma") != "" {
		t.Errorf("user turn ask = %+v", a)
	}
	if c := chainOf(t, s, "alpha"); c.Hops != 0 || c.From != "" || countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "alpha") != 1 {
		t.Errorf("user turn did not reset exchange: %+v", c)
	}
}

// Verify that a reply to the initiating bot is no-reply unless configured otherwise, and blocks further replies to that bot.
func TestAReplyIsNotifyOnlyAndEndsTheExchange(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(4, false)
	reply := admit(t, s, "beta", []string{"bot:alpha", "bot:gamma"}, "2", "turn-b", botAuthor("bot:alpha", 0), guard)
	if refusalOf(reply, "bot:alpha") != "" || !reply.Quiet["bot:alpha"] || reply.Quiet["bot:gamma"] {
		t.Fatalf("reply to sender = %+v", reply)
	}
	if expected := admit(t, chainStore(t), "beta", []string{"bot:alpha"}, "2", "turn-b", botAuthor("bot:alpha", 0), guardOf(4, true)); expected.Quiet["bot:alpha"] {
		t.Error("reply marked no-reply when LoopReplies is true")
	}
	quiet := ChainStart{Kind: FromBot, Author: botAuthor("bot:beta", reply.Hops()), Quiet: true}
	if err := s.Chains().Started(t.Context(), "alpha", quiet, guard); err != nil {
		t.Fatal(err)
	}
	back := admit(t, s, "alpha", []string{"bot:beta", "bot:gamma"}, "3", "turn-a", botAuthor("bot:beta", reply.Hops()), guard)
	if !strings.Contains(refusalOf(back, "bot:beta"), "no-reply") || refusalOf(back, "bot:gamma") != "" {
		t.Errorf("reply to no-reply message = %+v", back)
	}
	s = chainStore(t)
	if err := s.Chains().Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:conn-a/worker", 0), Quiet: true},
		guard); err != nil {
		t.Fatal(err)
	}
	a := admit(t, s, "beta", []string{"bot:conn-b/worker", "bot:conn-a/worker"}, "hi", "turn-1", botAuthor("bot:conn-a/worker", 0), guard)
	if refusalOf(a, "bot:conn-b/worker") != "" || !strings.Contains(refusalOf(a, "bot:conn-a/worker"), "no-reply") {
		t.Errorf("peer bot with matching name confused with sender: %+v", a)
	}
}

// Verify that releasing an unsent recipient restores its ask digest and reverts Sent when all recipients fail.
func TestASendThatNeverLeftReleasesItsAskAndItsMessage(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(2, true)
	failed := admit(t, s, "beta", []string{"bot:conn/gamma"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if err := s.Chains().Release(t.Context(), failed, "bot:conn/gamma"); err != nil {
		t.Fatal(err)
	}
	retry := admit(t, s, "beta", []string{"bot:conn/gamma"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if retry.Refusal != "" || len(retry.Refused) != 0 || retry.Hop != 2 || failed.Hop != 2 {
		t.Errorf("retry after release = %+v (prior %+v)", retry, failed)
	}

	s = chainStore(t)
	guard = guardOf(4, true)
	both := admit(t, s, "beta", []string{"bot:gamma", "bot:delta"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if err := s.Chains().Release(t.Context(), both, "bot:gamma"); err != nil {
		t.Fatal(err)
	}
	if c := chainOf(t, s, "beta"); c.Sent != both.Hop {
		t.Errorf("partial release reverted Sent to %d, want %d", c.Sent, both.Hop)
	}
	again := admit(t, s, "beta", []string{"bot:gamma", "bot:delta"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if refusalOf(again, "bot:gamma") != "" || !strings.Contains(refusalOf(again, "bot:delta"), "already sent") {
		t.Errorf("retry after partial release = %+v", again)
	}
	if err := s.Chains().Release(t.Context(), Admission{}, "bot:gamma"); err != nil {
		t.Errorf("releasing empty admission failed: %v", err)
	}
}

// Verify that relay-started turns apply pending ChainStart state when Ran runs or on subsequent start.
func TestTheRelaysStartsCountWhenTheirTurnRuns(t *testing.T) {
	t.Parallel()
	guard := guardOf(4, true)
	chains := func(s *Store) Chains { return s.Chains() }

	ran := chainStore(t)
	if err := chains(ran).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 3)}, guard); err != nil {
		t.Fatal(err)
	}
	if err := chains(ran).Ran(t.Context(), "beta", "turn-1", guard); err != nil {
		t.Fatal(err)
	}
	if c := chainOf(t, ran, "beta"); c.Hops != 3 || c.Waiting != nil || c.Turn != "turn-1" {
		t.Fatalf("ran turn left chain %+v", c)
	}
	if a := admit(t, ran, "beta", []string{"bot:gamma"}, "x", "turn-2", botAuthor("bot:alpha", 0), guard); a.Refusal == "" {
		t.Errorf("turn past limit = %+v", a)
	}

	never := chainStore(t)
	chains(never).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 3)}, guard)
	chains(never).Ran(t.Context(), "beta", "", guard)
	if c := chainOf(t, never, "beta"); c.Hops != 0 || c.Waiting != nil {
		t.Errorf("unstarted turn left chain %+v", c)
	}

	answered := chainStore(t)
	admit(t, answered, "beta", []string{"bot:gamma"}, "ask", "turn-1", botAuthor("bot:alpha", 0), guard)
	chains(answered).Started(t.Context(), "beta", ChainStart{Kind: Answer}, guard)
	chains(answered).Ran(t.Context(), "beta", "turn-2", guard)
	if c := chainOf(t, answered, "beta"); c.Hops != 3 || c.Sent != 3 {
		t.Errorf("answer turn left chain %+v", c)
	}

	handed := chainStore(t)
	chains(handed).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 2)}, guard)
	chains(handed).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 0)}, guard)
	if c := chainOf(t, handed, "beta"); c.Hops != 2 || c.Waiting == nil || c.Waiting.Author.Hops != 0 {
		t.Errorf("superseded pending start left chain %+v", c)
	}

	off := chainStore(t)
	chains(off).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 2)}, ChainGuard{})
	chains(off).Ran(t.Context(), "beta", "turn-1", ChainGuard{})
	if c := chainOf(t, off, "beta"); c.Hops != 0 || c.Waiting != nil {
		t.Errorf("disabled guard modified chain %+v", c)
	}
}

// Verify that stale exchanges reset automatically.
func TestAStaleExchangeStartsOver(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(2, true)
	admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-1", botAuthor("bot:alpha", 1), guard)
	if a := admit(t, s, "beta", []string{"bot:gamma"}, "two", "turn-2", botAuthor("bot:alpha", 0), guard); a.Refusal == "" {
		t.Fatalf("exchange did not hit limit: %+v", a)
	}
	aged(t, s, "beta", 2*time.Hour)
	if a := admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-3", botAuthor("bot:alpha", 0), guard); refusalOf(a, "bot:gamma") != "" ||
		a.Hop != 2 {
		t.Errorf("stale exchange did not reset: %+v", a)
	}
}

// Verify that a disabled guard skips all chain tracking and limits.
func TestADisabledGuardTurnsTheRulesOff(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	off := ChainGuard{Hops: 1}
	for n := range 4 {
		if err := s.Chains().Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 9), Quiet: true}, off); err != nil {
			t.Fatal(err)
		}
		a := admit(t, s, "beta", []string{"bot:alpha"}, "same", fmt.Sprintf("turn-%d", n), botAuthor("bot:alpha", 9), off)
		if refusalOf(a, "bot:alpha") != "" || a.Hops() != 0 || a.Quiet["bot:alpha"] || len(a.Asks) != 0 {
			t.Errorf("call %d with disabled guard = %+v", n, a)
		}
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains`) != 0 || countOf(t, s, `SELECT COUNT(*) FROM chain_asks`) != 0 {
		t.Error("disabled guard persisted chain state")
	}
}

// Verify that Rekey, Drop, and Prune keep chains and asks consistent with profile lifecycle.
func TestChainUpkeepFollowsTheProfiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := chainStore(t)
	guard := guardOf(4, true)
	if err := s.Chains().Started(ctx, "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 0), Quiet: true}, guard); err != nil {
		t.Fatal(err)
	}
	admit(t, s, "beta", []string{"bot:gamma"}, "ask", "turn-1", botAuthor("bot:alpha", 0), guard)
	admit(t, s, "gamma", []string{"bot:alpha"}, "ask", "turn-1", botAuthor("bot:beta", 0), guard)
	if _, err := s.Rekey(ctx, "alpha", "omega"); err != nil {
		t.Fatal(err)
	}
	if c := chainOf(t, s, "beta"); c.Quiet != "bot:omega" || c.From != "bot:omega" {
		t.Errorf("renamed bot markers persisted: %+v", c)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE recipient = ?`, "bot:omega") != 1 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE recipient = ?`, "bot:alpha") != 0 {
		t.Error("renamed recipient ask retained old name")
	}
	if _, err := s.Rekey(ctx, "beta", "delta"); err != nil {
		t.Fatal(err)
	}
	if chainOf(t, s, "delta").Hops == 0 || countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "beta") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "delta") != 1 {
		t.Error("renamed profile chain or asks retained old name")
	}
	if _, err := s.Drop(ctx, "delta"); err != nil {
		t.Fatal(err)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "delta") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "delta") != 0 {
		t.Error("deleted profile chain or asks remained")
	}
	admit(t, s, "kappa", []string{"bot:gamma"}, "ask", "turn-1", botAuthor("bot:alpha", 0), guard)
	aged(t, s, "gamma", Kept+time.Hour)
	if _, err := s.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "gamma") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "gamma") != 0 {
		t.Error("expired chain or asks remained")
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "kappa") != 1 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "kappa") != 1 {
		t.Error("active chain or asks were pruned")
	}
}
