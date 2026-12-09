package server

import "testing"

// A loop and a heartbeat follow the session a compression continued into the continuation, and one the continuation already has stays
// where it was set (upstream migrate_loop_to_session, migrate_heartbeat_to_session, _migrate_worker_automation)
func TestFollowHandsLoopsOnToTheContinuation(t *testing.T) {
	sets := map[string]*Set{"parent": {Loop: &Loop{Prompt: "loop", Status: active}, Heartbeat: &Heartbeat{Prompt: "beat", Status: active}}}
	follow(sets, "parent", "child")
	if parent, child := sets["parent"], sets["child"]; parent.Loop != nil || parent.Heartbeat != nil || child == nil || child.Loop == nil ||
		child.Loop.Prompt != "loop" || child.Heartbeat == nil || child.Heartbeat.Prompt != "beat" {
		t.Fatalf("after the hand-over the parent has %+v and the continuation %+v", parent, child)
	}
	sets = map[string]*Set{"parent": {Loop: &Loop{Prompt: "old"}, Heartbeat: &Heartbeat{Prompt: "old"}},
		"child": {Loop: &Loop{Prompt: "own"}}}
	follow(sets, "parent", "child")
	if parent, child := sets["parent"], sets["child"]; parent.Loop == nil || parent.Loop.Prompt != "old" || child.Loop.Prompt != "own" ||
		parent.Heartbeat != nil || child.Heartbeat == nil || child.Heartbeat.Prompt != "old" {
		t.Fatalf("with a loop of its own the continuation has %+v and the parent %+v", child, parent)
	}
}

// What a continued session keeps because the continuation has one of its own is ended, so it is never told as going on in a session no
// turn runs in, and one ended already stays as it ended
func TestSupersededEndsWhatTheContinuedSessionKept(t *testing.T) {
	set := &Set{Loop: &Loop{Prompt: "old", Status: active}, Heartbeat: &Heartbeat{Prompt: "old", Status: paused}}
	superseded(set)
	if set.Loop.Status != done || set.Loop.Reason == "" || set.Heartbeat.Status != done {
		t.Fatalf("a superseded set is %+v %+v", set.Loop, set.Heartbeat)
	}
	ended := &Set{Loop: &Loop{Prompt: "old", Status: done, Reason: "The agent said the task is done."}}
	superseded(ended)
	if ended.Loop.Reason != "The agent said the task is done." {
		t.Fatalf("a loop that ended already is told as %q", ended.Loop.Reason)
	}
	superseded(nil)
}

// A command in a continuation adopts what the sessions before it set, the nearest first, while an earlier session whose wakeup runs keeps
// its own until the wakeup ended
func TestAdoptTakesTheLoopsOfEarlierSessions(t *testing.T) {
	sets := map[string]*Set{
		"first":  {Loop: &Loop{Prompt: "first", Status: active}, Heartbeat: &Heartbeat{Prompt: "first", Status: active}},
		"second": {Loop: &Loop{Prompt: "second", Status: active}},
	}
	adopt(sets, "tip", []string{"second", "first"})
	tip, first, second := sets["tip"], sets["first"], sets["second"]
	if tip == nil || tip.Loop == nil || tip.Loop.Prompt != "second" || tip.Heartbeat == nil || tip.Heartbeat.Prompt != "first" {
		t.Fatalf("the continuation adopted %+v", tip)
	}
	if second.Loop != nil || first.Heartbeat != nil || first.Loop == nil || first.Loop.Status != done {
		t.Fatalf("the earlier sessions keep %+v and %+v", first, second)
	}
	sets = map[string]*Set{"before": {Loop: &Loop{Prompt: "running", Status: active, Awaiting: true}}}
	adopt(sets, "tip", []string{"before"})
	if before := sets["before"]; before.Loop == nil || before.Loop.Prompt != "running" || sets["tip"] != nil {
		t.Fatalf("a session whose wakeup runs gave up %+v, the continuation has %+v", before, sets["tip"])
	}
	adopt(sets, "tip", nil)
}
