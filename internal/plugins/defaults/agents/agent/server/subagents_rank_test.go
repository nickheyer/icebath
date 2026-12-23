package server

import (
	"slices"
	"testing"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// TestSubagentsRankActiveAndFailedFirst verifies the order in which the server lists subagents (SubagentsResponse.subagents and
// SubagentsResponse.current), so that no client ranks them itself: running first, then queued, then failed, errored or waiting to
// resume, then timed out or interrupted, then completed, and any other status last. A reply's live fan-out follows that order, then the
// shallowest subagent first, then the task order.
func TestSubagentsRankActiveAndFailedFirst(t *testing.T) {
	want := map[string]int{subagentRunning: 0, subagentQueued: 1, subagentFailed: 2, subagentError: 2, subagentWaiting: 2,
		subagentTimeout: 3, subagentInterrupted: 3, subagentCompleted: 4}
	if len(want) != len(subagentStatuses) {
		t.Fatalf("the test ranks %d statuses, and a subagent may have %d: %v", len(want), len(subagentStatuses), subagentStatuses)
	}
	for _, status := range subagentStatuses {
		rank, ranked := want[status]
		if !ranked {
			t.Errorf("the status %q is missing from this test's table", status)
			continue
		}
		if got := rankOf(status); got != rank {
			t.Errorf("rankOf(%q) = %d, want %d", status, got, rank)
		}
	}
	for _, status := range []string{"", "paused", "Running"} {
		if got := rankOf(status); got != 5 {
			t.Errorf("rankOf(%q) = %d, want 5, after every known status", status, got)
		}
	}

	var f fanout
	started := func(id string, depth, task int32) {
		f.apply(&agentv1.Subagent{Kind: "start", Id: id, Goal: "Goal " + id, Depth: depth, TaskIndex: task}, "s1")
	}
	ended := func(id, status string) {
		f.apply(&agentv1.Subagent{Kind: "complete", Id: id, Status: status}, "s1")
	}
	for task, id := range []string{"done", "cut", "late", "broke", "waits", "runs", "first"} {
		started(id, 0, int32(task))
	}
	f.apply(&agentv1.Subagent{Kind: "spawn_requested", Id: "asked", Goal: "Goal asked", TaskIndex: 7}, "s1")
	started("deep", 1, 0)
	ended("done", subagentCompleted)
	ended("cut", subagentInterrupted)
	ended("late", subagentTimeout)
	ended("broke", subagentError)
	ended("waits", subagentWaiting)
	// A status that a subagent reports in capital letters ranks like the same status in small letters.
	ended("first", "FAILED")
	var order []string
	for _, agent := range f.current("s1").GetSubagents() {
		order = append(order, agent.GetId())
	}
	if want := []string{"runs", "deep", "asked", "broke", "waits", "first", "cut", "late", "done"}; !slices.Equal(order, want) {
		t.Errorf("the live fan-out is listed as %v, want %v", order, want)
	}
}
