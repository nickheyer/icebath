package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// sentFrom returns ctx as a command a chat sender typed carries it: the sender as its author and its standing as a chat's.
func sentFrom(ctx context.Context, sender tools.Author) context.Context {
	return context.WithValue(tools.WithAuthor(ctx, sender), sentByKey{}, sentBy{author: sender, stand: standing{chat: true}})
}

// Verify, through the goal commands on a real session, that a goal a chat sender sets is theirs and its kickoff turn runs as them, that
// another chat sender who adds a subgoal takes the goal over, that the local user setting the goal again over that subgoal leaves it
// the subgoal writer's, and that once only the local user's words are left the goal and its kickoff are the local user's again.
func TestGoalsRunAsTheLastChatSenderWhoWroteIntoThem(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	// The session is kept busy, so each kickoff stays queued where it can be read.
	r.mu.Lock()
	r.busy = true
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.queue, r.busy = nil, false
		r.mu.Unlock()
	})
	kept := func(when string) *goalState {
		t.Helper()
		g, err := rig.a.loadGoal(ctx, rig.id)
		if err != nil || g == nil {
			t.Fatalf("goal %s = %+v, %v; want one", when, g, err)
		}
		return g
	}
	begun := func(when string) tools.Author {
		t.Helper()
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.queue) == 0 {
			t.Fatalf("no kickoff was queued %s", when)
		}
		by := r.queue[len(r.queue)-1].author
		r.queue = nil
		return by
	}
	first, second := tools.Author{ID: "user-a", Name: "User A"}, tools.Author{ID: "user-b", Name: "User B"}
	if _, _, err := rig.a.SetGoal(sentFrom(ctx, first), rig.id, "ship it", false, false); err != nil {
		t.Fatal(err)
	}
	if g, by := kept("after a chat sender set it"), begun("after a chat sender set the goal"); g.By != first || by != first {
		t.Fatalf("goal a chat sender set is %+v's and kicks off as %+v, want %+v for both", g.By, by, first)
	}
	if _, _, err := rig.a.AddSubgoal(sentFrom(ctx, second), rig.id, "tests pass"); err != nil {
		t.Fatal(err)
	}
	if g := kept("after another chat sender added a subgoal"); g.By != second || len(g.SubgoalsBy) != 1 || g.SubgoalsBy[0] != second {
		t.Fatalf("goal after another sender's subgoal is %+v's with subgoals by %+v, want %+v for both", g.By, g.SubgoalsBy, second)
	}
	if _, _, err := rig.a.SetGoal(ctx, rig.id, "ship it sooner", false, true); err != nil {
		t.Fatal(err)
	}
	if g, by := kept("after the local user set it over a kept subgoal"), begun("after the local user set it over a kept subgoal"); g.By != second ||
		by != second {
		t.Fatalf("goal the local user set over a chat sender's subgoal is %+v's and kicks off as %+v, want %+v for both", g.By, by, second)
	}
	if _, _, err := rig.a.ClearSubgoals(ctx, rig.id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rig.a.AddSubgoal(ctx, rig.id, "docs updated"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rig.a.SetGoal(ctx, rig.id, "ship it today", false, true); err != nil {
		t.Fatal(err)
	}
	if g, by := kept("after only the local user's words were left"), begun("after only the local user's words were left"); g.By != (tools.Author{}) ||
		by != (tools.Author{}) || len(g.Subgoals) != 1 {
		t.Fatalf("goal set over the local user's own subgoal is %+v's and kicks off as %+v with %d subgoals, want nobody's with one", g.By, by,
			len(g.Subgoals))
	}
}

// Verify that a goal's hidden continuation turn is queued as the chat sender the goal is by, rather than as the local user.
func TestGoalContinuationsRunAsTheGoalsSender(t *testing.T) {
	sender := tools.Author{ID: "user-a", Name: "User A"}
	a := newTestAgent(t, nil, nil)
	r := runFor("s1")
	r.busy = true
	a.continueGoal(r, sender, "Continue working toward the goal.")
	if len(r.queue) != 1 || !r.queue[0].goal || r.queue[0].author != sender {
		t.Fatalf("queued continuation = %+v, want one goal continuation by %+v", r.queue, sender)
	}
}

// Verify that two process results folded into one notice turn run as the chat sender behind either of them, never as the local user.
func TestFoldedNoticesKeepTheChatSenderBehindEither(t *testing.T) {
	sender := tools.Author{ID: "user-a", Name: "User A"}
	r := runFor("s1")
	r.pushNotice(queued{text: "Process proc-a finished.", notice: true, kind: noticeCompletion, key: noticeCompletion + ":proc-a",
		byline: byline{author: sender}})
	r.pushNotice(queued{text: "Process proc-b finished.", notice: true, kind: noticeCompletion, key: noticeCompletion + ":proc-b"})
	if len(r.queue) != 1 || r.queue[0].author != sender {
		t.Fatalf("queued notices = %+v, want one folded notice by %+v", r.queue, sender)
	}
}

// goalSlash wires /goal and /subgoal onto Agent.slash for wrote() dispatch tests without importing agent/slash.
type goalSlash struct{ a *Agent }

func (g goalSlash) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "goal", Run: func(ctx context.Context, call *slash.Call) (string, error) {
			note, _, err := g.a.SetGoal(ctx, call.SessionID, strings.TrimSpace(call.Argument), false, false)
			return note, err
		}},
		{Name: "subgoal", Run: func(ctx context.Context, call *slash.Call) (string, error) {
			rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(call.Argument), "add"))
			note, _, err := g.a.AddSubgoal(ctx, call.SessionID, rest)
			return note, err
		}},
	}
}

// TestAGoalTypedInAChatRunsAsItsSender verifies X414 R13 D11: /goal and /subgoal sent through wrote
// propagate the chat sender author into goalState.By, SubgoalsBy, and the queued kickoff turn.
func TestAGoalTypedInAChatRunsAsItsSender(t *testing.T) {
	rig := ledgered(t, false)
	rig.a.slash.Register(goalSlash{a: rig.a})
	ctx := t.Context()
	r := rig.run(t)

	// Keep the session busy so the kickoff turn stays queued for inspection.
	r.mu.Lock()
	r.busy = true
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.queue, r.busy = nil, false
		r.mu.Unlock()
	})

	userA := tools.Author{ID: "user-a"}
	if err := rig.a.wrote(ctx, rig.id, writing{
		text:   "/goal ship it",
		byline: byline{author: userA},
		stand:  standing{chat: true},
	}); err != nil {
		t.Fatalf("wrote(/goal): %v", err)
	}

	g, err := rig.a.loadGoal(ctx, rig.id)
	if err != nil || g == nil {
		t.Fatalf("loadGoal after /goal = (%+v, %v), want active goal", g, err)
	}
	if g.By != userA {
		t.Fatalf("goal.By = %+v, want %+v", g.By, userA)
	}
	r.mu.Lock()
	if len(r.queue) == 0 {
		r.mu.Unlock()
		t.Fatal("expected kickoff turn queued after /goal")
	}
	kickoffBy := r.queue[len(r.queue)-1].author
	r.queue = nil
	r.mu.Unlock()
	if kickoffBy != userA {
		t.Fatalf("kickoff turn author = %+v, want %+v", kickoffBy, userA)
	}

	userB := tools.Author{ID: "user-b"}
	if err := rig.a.wrote(ctx, rig.id, writing{
		text:   "/subgoal add check the tests",
		byline: byline{author: userB},
		stand:  standing{chat: true},
	}); err != nil {
		t.Fatalf("wrote(/subgoal add): %v", err)
	}

	g, err = rig.a.loadGoal(ctx, rig.id)
	if err != nil || g == nil {
		t.Fatalf("loadGoal after /subgoal add = (%+v, %v), want active goal", g, err)
	}
	if g.By != userB {
		t.Fatalf("goal.By after /subgoal add = %+v, want %+v", g.By, userB)
	}
	if len(g.SubgoalsBy) != 1 || g.SubgoalsBy[0] != userB {
		t.Fatalf("goal.SubgoalsBy = %+v, want [%+v]", g.SubgoalsBy, userB)
	}
}
