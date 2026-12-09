package gateway

import (
	"slices"
	"testing"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// An app that tells the same reaction twice leaves it stored, as the store would take a reaction set again back. An emoji with or without
// the mark that asks for its coloured form is one emoji, so its removal written the other way takes it back. A removal of a reaction the
// row does not hold, and a reaction on an app message that carries no reply, store nothing
func TestAReactionToldTwiceStaysOnTheReply(t *testing.T) {
	g, link, _, _ := owedHost(t)
	cfg := link.Config
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.ReactionsHeard, true); err != nil {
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
	react := func(message, emoji string, removed bool) {
		g.reacted(g.ctx, link, Message{Chat: Chat{ID: "c-u1", Kind: Direct}, From: Person{ID: "u1", Name: "Person u1"},
			Reaction: &Reaction{Message: message, Emoji: emoji, Removed: removed}})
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
	heart, plain := "❤️", "❤"
	react("f1", heart, false)
	react("f1", heart, false)
	if got := shown(); !slices.Equal(got, []string{"user:" + heart}) {
		t.Fatalf("after the same reaction told twice the row shows %q", got)
	}
	// The same emoji without the mark counts as the stored one, both set again and taken off
	react("f1", plain, false)
	if got := shown(); !slices.Equal(got, []string{"user:" + heart}) {
		t.Fatalf("after the emoji set again without its mark the row shows %q", got)
	}
	react("f1", plain, true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("after the removal of the emoji without its mark the row shows %q", got)
	}
	react("f1", heart, true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("a removal with no reaction stored left %q", got)
	}
	// A reaction on an app message that carries no reply of the session is stored nowhere
	react("elsewhere", heart, false)
	if got := shown(); len(got) != 0 {
		t.Fatalf("a reaction on another message left %q on the reply", got)
	}
	// A reaction set and taken back before the next user turn is never told to the agent
	pending, err := store.UnseenReactions(g.ctx, session, reactionAuthor)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("the agent would be told %+v", pending)
	}
}
