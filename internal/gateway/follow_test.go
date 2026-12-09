package gateway

import (
	"errors"
	"slices"
	"testing"
	"time"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

func TestAnAnswerIsOwedBeforeItsSendAndPaidOnceTaken(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("the chat was sent %q", posted)
	}
	owedNone(t, deliveries)
	sent, partly, behind := cursor(r)
	if sent != row || partly != nil || !behind.IsZero() {
		t.Fatalf("the chat stands at %d, %+v, %v after its answer", sent, partly, behind)
	}
	// Each message that carries the reply is kept with the row it posted, which a reaction on it is stored on
	r.mu.Lock()
	replied := slices.Clone(r.Replied)
	r.mu.Unlock()
	if !slices.Equal(replied, []replyPost{{ID: "f1", Message: row}}) {
		t.Fatalf("the reply's messages are kept as %+v", replied)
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
	// The reactions the display shows on the reply's row, as author:emoji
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
	// A profile that does not let the agent hear reactions stores none
	react("👍", false)
	if got := shown(); len(got) != 0 {
		t.Fatalf("a reaction the agent does not hear was stored: %q", got)
	}
	if err := cfg.Set(gatewayconfig.ReactionsHeard, true); err != nil {
		t.Fatal(err)
	}
	react("👍", false)
	if got := shown(); !slices.Equal(got, []string{"user:👍"}) {
		t.Fatalf("the reply's row shows %q", got)
	}
	// A second emoji takes the place of the first, the removal of another emoji keeps it, and its own removal takes it back
	react("🎉", false)
	if got := shown(); !slices.Equal(got, []string{"user:🎉"}) {
		t.Fatalf("after a second emoji the row shows %q", got)
	}
	react("👍", true)
	if got := shown(); !slices.Equal(got, []string{"user:🎉"}) {
		t.Fatalf("after the removal of another emoji the row shows %q", got)
	}
	react("🎉", true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("after its removal the row shows %q", got)
	}
}

func TestAFailedAnswerTheLedgerOwesHoldsNothingBack(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	chat := Chat{ID: "c-u1", Kind: Direct}
	talk(t, g, link, wrote(chat, "u1", "one"))
	r, second := owedAnswer(t, g, link, "u1", "two")
	// The first answer fails and is the ledger's from then on, so the second goes after it as the session wrote it
	conn.failingOnce(errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said two" {
		t.Fatalf("after the failed first answer the chat was sent %q", posted)
	}
	// The progress of the failed answer stays for the ledger's send of it
	if sent, partly, behind := cursor(r); sent != second || !behind.IsZero() || partly == nil || partly.Message >= second {
		t.Fatalf("the chat stands at %d, %+v, %v", sent, partly, behind)
	}
	if rows := owedFailed(t, deliveries); len(rows) != 1 || rows[0].LastError != "The server answered 502." {
		t.Fatalf("the ledger owes %+v", rows)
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
		t.Fatalf("a profile without the ledger kept %+v", rows)
	}
	// The failed first answer holds back the second, and the chat tries it again once its wait is over
	if sent, partly, behind := cursor(r); sent >= second || partly == nil || behind.IsZero() || len(conn.all()) != 0 {
		t.Fatalf("the chat stands at %d, %+v, %v without the ledger, sent %q", sent, partly, behind, conn.all())
	}
	conn.failing(1, nil)
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); !slices.Equal(posted, []string{"c-u1 You said one", "c-u1 You said two"}) {
		t.Fatalf("catching up sent %q", posted)
	}
	if sent, partly, behind := cursor(r); sent != second || partly != nil || !behind.IsZero() {
		t.Fatalf("the chat stands at %d, %+v, %v once caught up", sent, partly, behind)
	}
}

func TestAChatTriesAMessageAFewTimesOnItsOwn(t *testing.T) {
	r := &route{mu: memlock.New("route")}
	for _, want := range []time.Duration{firstBehind, 2 * firstBehind, 4 * firstBehind} {
		if !r.late() || r.waited != want || r.behind.IsZero() {
			t.Fatalf("a chat behind waits %v, want %v", r.waited, want)
		}
	}
	if lastBehind != 4*firstBehind {
		t.Fatalf("the last wait is %v", lastBehind)
	}
	// Past its last wait a chat waits for the next change of its session or the next connection
	if r.late() || !r.behind.IsZero() {
		t.Fatal("a chat is tried again past its last wait")
	}
}
