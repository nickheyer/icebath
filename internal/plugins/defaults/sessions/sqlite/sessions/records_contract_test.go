package sessions

import (
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify Resolve prioritizes exact ID matches, then unique ID prefixes within the profile, then titles,
// and returns ErrNotFound for ambiguous prefixes or missing references.
func TestSessionsContractResolveTakesAnIDOrAUniqueStart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"abc-one", "abc-one-more", "abd-two"} {
		storedSession(t, st, &sessionsv1.Session{Id: id})
	}
	titled := storedSession(t, st, &sessionsv1.Session{Title: "Roadmap"})
	for ref, want := range map[string]string{"abc-one": "abc-one", "abd": "abd-two", "abc-one-m": "abc-one-more", "Roadmap": titled} {
		got, err := st.Resolve(ctx, "default", ref)
		if err != nil || got.GetId() != want {
			t.Fatalf("Resolve(%q) = %q, %v, want %s", ref, got.GetId(), err, want)
		}
	}
	for _, ref := range []string{"ab", "abc", "sessions-nope"} {
		if got, err := st.Resolve(ctx, "default", ref); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("Resolve(%q) = %q, %v, want ErrNotFound", ref, got.GetId(), err)
		}
	}
}

// Verify branch, fork, spawned, and subagent child sessions do not inherit parent peer routing fields
// (only compression continuations preserve routing metadata).
func TestSessionsContractOnlyAContinuationTakesTheChatFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, &sessionsv1.Session{Source: "telegram", Peer: &sessionsv1.Peer{SessionKey: "agent:main:s", ChatId: "c2",
		ChatType: "private", ThreadId: "t1", UserId: "u1"}})
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationFork, sessions.RelationSpawned, sessions.RelationSubagent} {
		child := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: relation, Source: "telegram"})
		got, err := st.Get(ctx, child)
		if err != nil {
			t.Fatal(err)
		}
		if peer := got.GetPeer(); peer.GetSessionKey() != "" || peer.GetChatId() != "" || peer.GetChatType() != "" || peer.GetThreadId() != "" ||
			peer.GetUserId() != "" {
			t.Fatalf("%s child inherited parent peer metadata: %v", relation, peer)
		}
	}
}
