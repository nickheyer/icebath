package gateway

import (
	"slices"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Duplicate reaction additions remain stored, variation selectors match plain emoji, and unmatched removals or off-reply reactions are ignored.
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
	heart, plain := "❤️", "❤"
	react("f1", heart, false)
	react("f1", heart, false)
	if got := shown(); !slices.Equal(got, []string{"user:" + heart}) {
		t.Fatalf("after duplicate reaction, row shows %q", got)
	}
	// Variation-selector-free emoji match the stored reaction for both add and remove.
	react("f1", plain, false)
	if got := shown(); !slices.Equal(got, []string{"user:" + heart}) {
		t.Fatalf("after plain emoji re-add, row shows %q", got)
	}
	react("f1", plain, true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("after plain emoji removal, row shows %q", got)
	}
	react("f1", heart, true)
	if got := shown(); len(got) != 0 {
		t.Fatalf("removal without stored reaction left %q", got)
	}
	// Reactions on non-reply messages are not stored.
	react("elsewhere", heart, false)
	if got := shown(); len(got) != 0 {
		t.Fatalf("reaction on unrelated message left %q", got)
	}
	// Added and removed reactions before the next turn leave no pending agent notifications.
	pending, err := store.UnseenReactions(g.ctx, session, reactionAuthor)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("unexpected pending reactions: %+v", pending)
	}
}
