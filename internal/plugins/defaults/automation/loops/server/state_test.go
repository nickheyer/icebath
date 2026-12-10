package server

import "testing"

// Verify that loops and heartbeats migrate to the continuation session unless the continuation already has a loop or heartbeat.
func TestFollowHandsLoopsOnToTheContinuation(t *testing.T) {
	sets := map[string]*Set{"parent": {Loop: &Loop{Prompt: "loop", Status: active}, Heartbeat: &Heartbeat{Prompt: "beat", Status: active}}}
	follow(sets, "parent", "child")
	if parent, child := sets["parent"], sets["child"]; parent.Loop != nil || parent.Heartbeat != nil || child == nil || child.Loop == nil ||
		child.Loop.Prompt != "loop" || child.Heartbeat == nil || child.Heartbeat.Prompt != "beat" {
		t.Fatalf("after migration: parent=%+v, child=%+v", parent, child)
	}
	sets = map[string]*Set{"parent": {Loop: &Loop{Prompt: "old"}, Heartbeat: &Heartbeat{Prompt: "old"}},
		"child": {Loop: &Loop{Prompt: "own"}}}
	follow(sets, "parent", "child")
	if parent, child := sets["parent"], sets["child"]; parent.Loop == nil || parent.Loop.Prompt != "old" || child.Loop.Prompt != "own" ||
		parent.Heartbeat != nil || child.Heartbeat == nil || child.Heartbeat.Prompt != "old" {
		t.Fatalf("with existing child loop: child=%+v, parent=%+v", child, parent)
	}
}

// Verify that superseded marks active or paused items done while preserving an already-done reason.
func TestSupersededEndsWhatTheContinuedSessionKept(t *testing.T) {
	set := &Set{Loop: &Loop{Prompt: "old", Status: active}, Heartbeat: &Heartbeat{Prompt: "old", Status: paused}}
	superseded(set)
	if set.Loop.Status != done || set.Loop.Reason == "" || set.Heartbeat.Status != done {
		t.Fatalf("superseded set: loop=%+v heartbeat=%+v", set.Loop, set.Heartbeat)
	}
	ended := &Set{Loop: &Loop{Prompt: "old", Status: done, Reason: "The agent marked the task complete."}}
	superseded(ended)
	if ended.Loop.Reason != "The agent marked the task complete." {
		t.Fatalf("ended loop reason = %q, want preserved reason", ended.Loop.Reason)
	}
	superseded(nil)
}

// Verify that adopt migrates loops and heartbeats nearest-first while skipping sessions with active wakeups.
func TestAdoptTakesTheLoopsOfEarlierSessions(t *testing.T) {
	sets := map[string]*Set{
		"first":  {Loop: &Loop{Prompt: "first", Status: active}, Heartbeat: &Heartbeat{Prompt: "first", Status: active}},
		"second": {Loop: &Loop{Prompt: "second", Status: active}},
	}
	adopt(sets, "tip", []string{"second", "first"})
	tip, first, second := sets["tip"], sets["first"], sets["second"]
	if tip == nil || tip.Loop == nil || tip.Loop.Prompt != "second" || tip.Heartbeat == nil || tip.Heartbeat.Prompt != "first" {
		t.Fatalf("adopted tip = %+v", tip)
	}
	if second.Loop != nil || first.Heartbeat != nil || first.Loop == nil || first.Loop.Status != done {
		t.Fatalf("earlier sessions: first=%+v second=%+v", first, second)
	}
	sets = map[string]*Set{"before": {Loop: &Loop{Prompt: "running", Status: active, Awaiting: true}}}
	adopt(sets, "tip", []string{"before"})
	if before := sets["before"]; before.Loop == nil || before.Loop.Prompt != "running" || sets["tip"] != nil {
		t.Fatalf("active wakeup was migrated: before=%+v tip=%+v", before, sets["tip"])
	}
	adopt(sets, "tip", nil)
}
