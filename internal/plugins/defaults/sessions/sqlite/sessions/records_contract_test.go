package sessions

import (
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Resolve takes an exact id first, also where a longer id starts with it, then an id start that one session of the profile has, and a
// title; an id start that two sessions share and a reference nobody has find nothing (upstream test_resolve_session_id_prefixes,
// test_missing_id_read_surfaces resolve_id)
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
			t.Fatalf("Resolve(%q) = %q, %v, want not found", ref, got.GetId(), err)
		}
	}
}

// A session made from another as a branch, a fork, a spawned or a subagent session takes none of its parent's chat facts, which only the
// continuation of a summary carries over (upstream test_compression_fork_inherits_routing_columns, the arm of a child that is no
// compression fork; the continuation arm is TestContinueTakesTheParentsConversationFacts)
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
			t.Fatalf("a %s child took the chat facts %v of its parent", relation, peer)
		}
	}
}
