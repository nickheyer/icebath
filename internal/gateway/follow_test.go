package gateway

import (
	"errors"
	"slices"
	"testing"
	"time"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

func TestAnAnswerIsOwedBeforeItsSendAndPaidOnceTaken(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("unexpected posted messages: %q", posted)
	}
	owedNone(t, deliveries)
	sent, partly, behind := cursor(r)
	if sent != row || partly != nil || !behind.IsZero() {
		t.Fatalf("unexpected route state after answer: sent=%d, partly=%+v, behind=%v", sent, partly, behind)
	}
	// Each reply message ID is mapped to its transcript row for reaction tracking.
	r.mu.Lock()
	replied := slices.Clone(r.Replied)
	r.mu.Unlock()
	if !slices.Equal(replied, []replyPost{{ID: "f1", Message: row}}) {
		t.Fatalf("unexpected replied mapping: %+v", replied)
	}
}

func TestAReactionOnAReplyIsStoredOnItsRow(t *testing.T) {
	g, link, _, _ := owedHost(t)
	cfg := link.Config
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	r, row := owedAnswer(t, g, link, "u1", "hi")
	g.catchUp(g.ctx, link, r)
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	react := func(emoji string, removed bool) {
		g.reacted(g.ctx, link, Message{Chat: Chat{ID: "c-u1", Kind: Direct}, From: Person{ID: "u1", Name: "Person u1"},
			Reaction: &Reaction{Message: "f1", Emoji: emoji, Removed: removed}})
	}
	// shown returns stored display reactions on row as "author:emoji".
	shown := func() []string {
		t.Helper()
		messages, err := store.Messages(g.ctx, session, sessions.Display)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, message := range messages {
			if message.GetId() != row {
				continue
			}
			for _, reaction := range message.GetReactions() {
				out = append(out, reaction.GetAuthor()+":"+reaction.GetEmoji())
			}
		}
		return out
	}
	// Reactions are ignored when ReactionsHeard is disabled.
	react("👍", false)
	if got := shown(); len(got) != 0 {
		t.Fatalf("reaction stored despite ReactionsHeard=false: %q", got)
	}
	if err := cfg.Set(gatewayconfig.ReactionsHeard, true); err != nil {
		t.Fatal(err)
	}
	react("👍", false)
	if got := shown(); !slices.Equal(got, []string{"user:👍"}) {
		t.Fatalf("unexpected reactions on row: %q", got)
	}
	// Adding a new emoji replaces the old one; removing another emoji keeps it; removing itself clears it.
	react("🎉", false)
	if got := shown(); !slices.Equal(got, []string{"user:🎉"}) {
		t.Fatalf("after second emoji, row shows %q", got)
	}
	react("👍", true)
	if got := shown(); !slices.Equal(got, []string{"user:🎉"}) {
		t.Fatalf("after removing unrelated emoji, row shows %q", got)
	}
	react("🎉", true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("after removing reaction, row shows %q", got)
	}
}

func TestAFailedAnswerTheLedgerOwesHoldsNothingBack(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	chat := Chat{ID: "c-u1", Kind: Direct}
	talk(t, g, link, wrote(chat, "u1", "one"))
	r, second := owedAnswer(t, g, link, "u1", "two")
	// The first answer fails into the ledger, allowing the second answer to deliver in order.
	conn.failingOnce(errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said two" {
		t.Fatalf("unexpected posted messages after first failure: %q", posted)
	}
	// Partial progress for the failed first answer stays for ledger retry.
	if sent, partly, behind := cursor(r); sent != second || !behind.IsZero() || partly == nil || partly.Message >= second {
		t.Fatalf("unexpected route state: sent=%d, partly=%+v, behind=%v", sent, partly, behind)
	}
	if rows := owedFailed(t, deliveries); len(rows) != 1 || rows[0].LastError != "The server answered 502." {
		t.Fatalf("unexpected ledger obligations: %+v", rows)
	}
}

func TestWithoutTheLedgerTheChatCatchesUpOnItsOwn(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	if err := link.Config.Set(gatewayconfig.DeliveryLedger, false); err != nil {
		t.Fatal(err)
	}
	chat := Chat{ID: "c-u1", Kind: Direct}
	talk(t, g, link, wrote(chat, "u1", "one"))
	r, second := owedAnswer(t, g, link, "u1", "two")
	conn.failing(1, errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	if rows := owedFailed(t, deliveries); len(rows) != 0 {
		t.Fatalf("unexpected ledger rows with DeliveryLedger disabled: %+v", rows)
	}
	// Without the ledger, the failed first answer blocks the second and enters backoff.
	if sent, partly, behind := cursor(r); sent >= second || partly == nil || behind.IsZero() || len(conn.all()) != 0 {
		t.Fatalf("unexpected route state without ledger: sent=%d, partly=%+v, behind=%v, posted=%q", sent, partly, behind, conn.all())
	}
	conn.failing(1, nil)
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); !slices.Equal(posted, []string{"c-u1 You said one", "c-u1 You said two"}) {
		t.Fatalf("unexpected catch-up messages: %q", posted)
	}
	if sent, partly, behind := cursor(r); sent != second || partly != nil || !behind.IsZero() {
		t.Fatalf("unexpected route state after catch-up: sent=%d, partly=%+v, behind=%v", sent, partly, behind)
	}
}

func TestAChatTriesAMessageAFewTimesOnItsOwn(t *testing.T) {
	r := &route{mu: memlock.New("route")}
	for _, want := range []time.Duration{firstBehind, 2 * firstBehind, 4 * firstBehind} {
		if !r.late() || r.waited != want || r.behind.IsZero() {
			t.Fatalf("backoff delay = %v, want %v", r.waited, want)
		}
	}
	if lastBehind != 4*firstBehind {
		t.Fatalf("lastBehind = %v, want %v", lastBehind, 4*firstBehind)
	}
	// After max backoff, the route waits for a session change or reconnect.
	if r.late() || !r.behind.IsZero() {
		t.Fatal("late returned true after max backoff")
	}
}
