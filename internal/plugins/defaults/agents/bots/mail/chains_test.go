package mail

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// chainStore returns a store of the bots of settings of the test's own, its file made at the first write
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

// guardOf returns the loop guard on, with the most messages of an exchange given, replies expecting an answer when replies
func guardOf(hops int, replies bool) ChainGuard {
	return ChainGuard{On: true, Hops: hops, Replies: replies, Stale: time.Hour}
}

// A bot author of the test's own, carrying the hops its message said
func botAuthor(id string, hops int) tools.Author {
	return tools.Author{ID: id, Name: strings.TrimPrefix(id, "bot:"), Bot: true, Hops: hops}
}

// A person, whose message ends an exchange
var person = tools.Author{ID: "user-1", Name: "Sam"}

// refusalOf returns why one recipient of the admission was refused, the whole call's refusal first, empty when it was let through
func refusalOf(a Admission, recipient string) string {
	return a.Refusal + a.Refused[recipient]
}

// chainOf returns the chain of the bot as the store keeps it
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

// countOf returns the number of rows of the table that the query selects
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

// aged moves the last moves of the chain of the bot back by the age given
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

// admit makes one call of the message tool of the bot in the turn, failing the test on an error of the store
func admit(t *testing.T, s *Store, bot string, recipients []string, body, turn string, author tools.Author, guard ChainGuard) Admission {
	t.Helper()
	a, err := s.Chains().Admit(t.Context(), bot, recipients, body, turn, author, guard)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Two bots answering each other stop at the most messages of an exchange: each side counts its own turns and takes the count the other
// carries when it is further, so the fifth message of a ping pong with a limit of four is never sent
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
				t.Errorf("the call was refused for %q", why)
			}
			break
		}
		sent = append(sent, n)
		author = botAuthor("bot:"+sender, a.Hops())
		sender, receiver = receiver, sender
	}
	if fmt.Sprint(sent) != "[1 2 3 4]" {
		t.Errorf("the exchange sent %v", sent)
	}
}

// A bot's own count goes up with every turn another bot starts, so a message that claims to be the first every time still reaches the
// limit, and every call in one bot's turn is one message more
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
		t.Errorf("a message claiming to be the first was let through %v", allowed)
	}

	s = chainStore(t)
	guard = guardOf(2, true)
	first := admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-1", botAuthor("bot:alpha", 1), guard)
	second := admit(t, s, "beta", []string{"bot:delta"}, "two", "turn-1", botAuthor("bot:alpha", 1), guard)
	if refusalOf(first, "bot:gamma") != "" || first.Hops() != 2 {
		t.Errorf("the first call of the turn was %+v", first)
	}
	if second.Refusal == "" || second.Hop != 0 || len(second.Asks) != 0 {
		t.Errorf("the second call of the turn past the limit was %+v", second)
	}
}

// A person's turn spends nothing of an exchange: it may send to many bots and send the same twice, and it ends the exchange it came into,
// its asks gone
func TestAPersonStartsANewExchange(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(1, false)
	for i, recipient := range []string{"bot:b", "bot:c", "bot:b"} {
		if a := admit(t, s, "alpha", []string{recipient}, "status?", "turn-1", person, guard); refusalOf(a, recipient) != "" || a.Hops() != 0 {
			t.Errorf("send %d of a person's turn was %+v", i+1, a)
		}
	}
	s = chainStore(t)
	guard = guardOf(4, true)
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "status?", "turn-1", botAuthor("bot:beta", 0), guard); refusalOf(a, "bot:gamma") != "" {
		t.Fatalf("the first ask was refused: %+v", a)
	}
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "  status?\n", "turn-1", botAuthor("bot:beta", 0), guard); !strings.Contains(
		refusalOf(a, "bot:gamma"), "already sent") {
		t.Errorf("the same ask again was %+v", a)
	}
	if a := admit(t, s, "alpha", []string{"bot:gamma"}, "status?", "turn-2", person, guard); refusalOf(a, "bot:gamma") != "" {
		t.Errorf("a person's turn could not ask again: %+v", a)
	}
	if c := chainOf(t, s, "alpha"); c.Hops != 0 || c.From != "" || countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "alpha") != 1 {
		t.Errorf("a person's turn left the exchange %+v", c)
	}
}

// A reply to the bot whose message started the turn needs no answer unless replies expect one, and a message that needs no answer ends the
// exchange with its author alone: a reply to it is refused while a third bot may still be asked, the ids compared whole
func TestAReplyIsNotifyOnlyAndEndsTheExchange(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(4, false)
	reply := admit(t, s, "beta", []string{"bot:alpha", "bot:gamma"}, "2", "turn-b", botAuthor("bot:alpha", 0), guard)
	if refusalOf(reply, "bot:alpha") != "" || !reply.Quiet["bot:alpha"] || reply.Quiet["bot:gamma"] {
		t.Fatalf("a reply to the bot that wrote was %+v", reply)
	}
	if expected := admit(t, chainStore(t), "beta", []string{"bot:alpha"}, "2", "turn-b", botAuthor("bot:alpha", 0), guardOf(4, true)); expected.Quiet["bot:alpha"] {
		t.Error("a reply was made notify-only while replies expect an answer")
	}
	quiet := ChainStart{Kind: FromBot, Author: botAuthor("bot:beta", reply.Hops()), Quiet: true}
	if err := s.Chains().Started(t.Context(), "alpha", quiet, guard); err != nil {
		t.Fatal(err)
	}
	back := admit(t, s, "alpha", []string{"bot:beta", "bot:gamma"}, "3", "turn-a", botAuthor("bot:beta", reply.Hops()), guard)
	if !strings.Contains(refusalOf(back, "bot:beta"), "needs no answer") || refusalOf(back, "bot:gamma") != "" {
		t.Errorf("an answer to a message that needs none was %+v", back)
	}
	s = chainStore(t)
	if err := s.Chains().Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:conn-a/worker", 0), Quiet: true},
		guard); err != nil {
		t.Fatal(err)
	}
	a := admit(t, s, "beta", []string{"bot:conn-b/worker", "bot:conn-a/worker"}, "hi", "turn-1", botAuthor("bot:conn-a/worker", 0), guard)
	if refusalOf(a, "bot:conn-b/worker") != "" || !strings.Contains(refusalOf(a, "bot:conn-a/worker"), "needs no answer") {
		t.Errorf("a bot of the same name elsewhere was judged as the one that wrote: %+v", a)
	}
}

// A call whose message never left hands back its ask and, once no recipient of it is left, its message of the exchange, so sending it again
// is neither a repeat nor one message more; a recipient whose message did leave keeps its ask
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
		t.Errorf("the send again was %+v after %+v", retry, failed)
	}

	s = chainStore(t)
	guard = guardOf(4, true)
	both := admit(t, s, "beta", []string{"bot:gamma", "bot:delta"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if err := s.Chains().Release(t.Context(), both, "bot:gamma"); err != nil {
		t.Fatal(err)
	}
	if c := chainOf(t, s, "beta"); c.Sent != both.Hop {
		t.Errorf("a call one recipient of which was reached handed back its message: sent %d", c.Sent)
	}
	again := admit(t, s, "beta", []string{"bot:gamma", "bot:delta"}, "ping", "turn-1", botAuthor("bot:alpha", 0), guard)
	if refusalOf(again, "bot:gamma") != "" || !strings.Contains(refusalOf(again, "bot:delta"), "already sent") {
		t.Errorf("after one recipient was handed back the call was %+v", again)
	}
	if err := s.Chains().Release(t.Context(), Admission{}, "bot:gamma"); err != nil {
		t.Errorf("releasing a call that reserved nothing failed: %v", err)
	}
}

// The start of a turn the relay hands a bot counts once its turn ran or its first message goes: a turn that never ran counts nothing, an
// answer runs the exchange one past the last message the bot sent, and a start no message took up is taken up when the next one is handed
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
		t.Fatalf("a bot's turn that ran left the chain %+v", c)
	}
	if a := admit(t, ran, "beta", []string{"bot:gamma"}, "x", "turn-2", botAuthor("bot:alpha", 0), guard); a.Refusal == "" {
		t.Errorf("the next turn past the limit was %+v", a)
	}

	never := chainStore(t)
	chains(never).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 3)}, guard)
	chains(never).Ran(t.Context(), "beta", "", guard)
	if c := chainOf(t, never, "beta"); c.Hops != 0 || c.Waiting != nil {
		t.Errorf("a turn that never ran left the chain %+v", c)
	}

	answered := chainStore(t)
	admit(t, answered, "beta", []string{"bot:gamma"}, "ask", "turn-1", botAuthor("bot:alpha", 0), guard)
	chains(answered).Started(t.Context(), "beta", ChainStart{Kind: Answer}, guard)
	chains(answered).Ran(t.Context(), "beta", "turn-2", guard)
	if c := chainOf(t, answered, "beta"); c.Hops != 3 || c.Sent != 3 {
		t.Errorf("an answer to the bot's message left the chain %+v", c)
	}

	handed := chainStore(t)
	chains(handed).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 2)}, guard)
	chains(handed).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 0)}, guard)
	if c := chainOf(t, handed, "beta"); c.Hops != 2 || c.Waiting == nil || c.Waiting.Author.Hops != 0 {
		t.Errorf("a start handed over before the next was not taken up: %+v", c)
	}

	off := chainStore(t)
	chains(off).Started(t.Context(), "beta", ChainStart{Kind: FromBot, Author: botAuthor("bot:alpha", 2)}, ChainGuard{})
	chains(off).Ran(t.Context(), "beta", "turn-1", ChainGuard{})
	if c := chainOf(t, off, "beta"); c.Hops != 0 || c.Waiting != nil {
		t.Errorf("the guard off still kept the chain %+v", c)
	}
}

// An exchange no message moved for as long as one lasts is over, and the next bot's message starts a new one
func TestAStaleExchangeStartsOver(t *testing.T) {
	t.Parallel()
	s := chainStore(t)
	guard := guardOf(2, true)
	admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-1", botAuthor("bot:alpha", 1), guard)
	if a := admit(t, s, "beta", []string{"bot:gamma"}, "two", "turn-2", botAuthor("bot:alpha", 0), guard); a.Refusal == "" {
		t.Fatalf("the exchange did not reach its limit: %+v", a)
	}
	aged(t, s, "beta", 2*time.Hour)
	if a := admit(t, s, "beta", []string{"bot:gamma"}, "one", "turn-3", botAuthor("bot:alpha", 0), guard); refusalOf(a, "bot:gamma") != "" ||
		a.Hop != 2 {
		t.Errorf("a stale exchange did not start over: %+v", a)
	}
}

// With the guard off every message goes as it is: no refusal, no count, no reply made notify-only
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
			t.Errorf("call %d with the guard off was %+v", n, a)
		}
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains`) != 0 || countOf(t, s, `SELECT COUNT(*) FROM chain_asks`) != 0 {
		t.Error("the guard off kept a chain")
	}
}

// Upkeep follows the profiles: a renamed profile's chain, its asks and every mark that names its bot take the new name, a deleted profile's
// chain and asks go, and the chains no message moved for as long as deliveries are kept go with their asks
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
		t.Errorf("a renamed bot's marks stayed: %+v", c)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE recipient = ?`, "bot:omega") != 1 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE recipient = ?`, "bot:alpha") != 0 {
		t.Error("an ask of the renamed bot kept its old name")
	}
	if _, err := s.Rekey(ctx, "beta", "delta"); err != nil {
		t.Fatal(err)
	}
	if chainOf(t, s, "delta").Hops == 0 || countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "beta") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "delta") != 1 {
		t.Error("the renamed profile's chain or asks kept the old name")
	}
	if _, err := s.Drop(ctx, "delta"); err != nil {
		t.Fatal(err)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "delta") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "delta") != 0 {
		t.Error("a deleted profile's chain or asks stayed")
	}
	admit(t, s, "kappa", []string{"bot:gamma"}, "ask", "turn-1", botAuthor("bot:alpha", 0), guard)
	aged(t, s, "gamma", Kept+time.Hour)
	if _, err := s.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "gamma") != 0 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "gamma") != 0 {
		t.Error("a chain no message moved for the time kept stayed")
	}
	if countOf(t, s, `SELECT COUNT(*) FROM chains WHERE bot = ?`, "kappa") != 1 ||
		countOf(t, s, `SELECT COUNT(*) FROM chain_asks WHERE bot = ?`, "kappa") != 1 {
		t.Error("a chain that moved lately was pruned")
	}
}
