package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Subagent statuses: the two in flight, the one of a stopped subagent waiting to resume, and the ones a subagent ends with.
const (
	subagentQueued      = "queued"
	subagentRunning     = "running"
	subagentCompleted   = "completed"
	subagentFailed      = "failed"
	subagentError       = "error"
	subagentTimeout     = "timeout"
	subagentInterrupted = "interrupted"
	subagentWaiting     = "waiting_to_resume"
)

// subagentStatuses lists every status a subagent of a fan-out may have.
var subagentStatuses = []string{subagentCompleted, subagentError, subagentFailed, subagentInterrupted, subagentQueued, subagentRunning,
	subagentTimeout, subagentWaiting}

// fanout is the fan-out of subagents the replies of a root run started since it was last saved, each the merge of every event it sent.
// It is guarded by the run's mu, the lock every subagent event is published under (child.publish).
type fanout struct {
	agents []*agentv1.Subagent
	// closing marks a reply that ended with subagents still in flight: the fan-out is saved once the last of them completes.
	closing bool
}

// subagentKey returns the ID a subagent event is merged under: its own, or the delegation and task it ran for.
func subagentKey(event *agentv1.Subagent) string {
	return cmp.Or(event.GetId(), fmt.Sprintf("%s:%d", event.GetDelegationId(), event.GetTaskIndex()))
}

// apply merges a subagent event into the fan-out, and returns the fan-out to save when the event completes the last subagent of a reply
// that already ended. An event of a subagent the fan-out does not hold yet starts one only when it says the subagent was asked for or
// started.
func (f *fanout) apply(event *agentv1.Subagent, session string) *agentv1.SpawnTree {
	id, kind := subagentKey(event), event.GetKind()
	at := slices.IndexFunc(f.agents, func(a *agentv1.Subagent) bool { return a.GetId() == id })
	var base *agentv1.Subagent
	switch {
	case at >= 0:
		base = f.agents[at]
	case kind != "spawn_requested" && kind != "start":
		return nil
	default:
		base = &agentv1.Subagent{Id: id, Status: subagentRunning, TaskCount: 1, Started: cmp.Or(event.GetStarted(), timestamppb.Now())}
	}
	next := mergedSubagent(base, event)
	next.Id = id
	switch kind {
	case "spawn_requested", "start":
		if !finalStatus(base.GetStatus()) {
			next.Status = subagentQueued
			if kind == "start" {
				next.Status = subagentRunning
			}
		}
	case "thinking", "progress", "tool":
		next.Status = keptStatus(base.GetStatus())
	case "complete":
		next.Status = statusOf(event.GetStatus(), subagentCompleted)
		next.Summary = cmp.Or(event.GetSummary(), event.GetText(), base.GetSummary())
		if event.GetDurationSeconds() == 0 {
			next.DurationSeconds = base.GetDurationSeconds()
		}
	}
	if at >= 0 {
		f.agents[at] = next
	} else {
		f.agents = append(f.agents, next)
		slices.SortStableFunc(f.agents, func(x, y *agentv1.Subagent) int {
			return cmp.Or(cmp.Compare(x.GetDepth(), y.GetDepth()), cmp.Compare(x.GetTaskIndex(), y.GetTaskIndex()))
		})
	}
	if kind == "complete" && f.closing {
		return f.finish(session)
	}
	return nil
}

// mergedSubagent returns a copy of base with every non-zero field of event over it, the kind of event, and the first start time.
func mergedSubagent(base, event *agentv1.Subagent) *agentv1.Subagent {
	next := proto.CloneOf(base)
	for _, field := range []struct {
		to   *string
		from string
	}{{&next.DelegationId, event.GetDelegationId()}, {&next.ParentId, event.GetParentId()}, {&next.SessionId, event.GetSessionId()},
		{&next.Goal, event.GetGoal()}, {&next.Model, event.GetModel()}, {&next.Role, event.GetRole()},
		{&next.Transcript, event.GetTranscript()}, {&next.FailureReason, event.GetFailureReason()},
		{&next.FailureWords, event.GetFailureWords()}} {
		if field.from != "" {
			*field.to = field.from
		}
	}
	for _, field := range []struct {
		to   *int32
		from int32
	}{{&next.Depth, event.GetDepth()}, {&next.TaskIndex, event.GetTaskIndex()}, {&next.TaskCount, event.GetTaskCount()},
		{&next.ToolCount, event.GetToolCount()}, {&next.ApiCalls, event.GetApiCalls()}} {
		if field.from != 0 {
			*field.to = field.from
		}
	}
	for _, field := range []struct {
		to   *int64
		from int64
	}{{&next.InputTokens, event.GetInputTokens()}, {&next.OutputTokens, event.GetOutputTokens()},
		{&next.ReasoningTokens, event.GetReasoningTokens()}} {
		if field.from != 0 {
			*field.to = field.from
		}
	}
	if event.GetDurationSeconds() != 0 {
		next.DurationSeconds = event.GetDurationSeconds()
	}
	if event.GetCost() != 0 {
		next.Cost = event.GetCost()
	}
	if event.GetFilesRead() != nil {
		next.FilesRead = event.GetFilesRead()
	}
	if event.GetFilesWritten() != nil {
		next.FilesWritten = event.GetFilesWritten()
	}
	if event.GetOutputTail() != nil {
		next.OutputTail = event.GetOutputTail()
	}
	if event.GetStarted() != nil && next.GetStarted() == nil {
		next.Started = event.GetStarted()
	}
	if event.GetTool() != "" {
		next.Tool, next.Preview = event.GetTool(), event.GetPreview()
	}
	if event.GetText() != "" {
		next.Text = event.GetText()
	}
	next.Kind = event.GetKind()
	return next
}

// inFlight reports whether a subagent is still queued or running.
func (f *fanout) inFlight() bool {
	return slices.ContainsFunc(f.agents, func(a *agentv1.Subagent) bool { return inFlight(a.GetStatus()) })
}

// finish returns the fan-out to save once the reply that started it ended, and empties it, or returns nil and marks it closing while
// a subagent is still in flight, so it is saved when the last one completes.
func (f *fanout) finish(session string) *agentv1.SpawnTree {
	if len(f.agents) == 0 {
		f.closing = false
		return nil
	}
	if f.inFlight() {
		f.closing = true
		return nil
	}
	tree := f.tree(session)
	tree.Finished = timestamppb.Now()
	f.agents, f.closing = nil, false
	return tree
}

// drain returns the fan-out with its statuses as they stand, for a server that stops, and empties it. It returns nil for an empty
// fan-out.
func (f *fanout) drain(session string) *agentv1.SpawnTree {
	if len(f.agents) == 0 {
		return nil
	}
	tree := f.tree(session)
	tree.Finished = timestamppb.Now()
	f.agents, f.closing = nil, false
	return tree
}

// tree returns a copy of the fan-out as a spawn tree of session, with its label and earliest start.
func (f *fanout) tree(session string) *agentv1.SpawnTree {
	tree := &agentv1.SpawnTree{SessionId: session, Label: spawnLabel(f.agents)}
	for _, a := range f.agents {
		if started := a.GetStarted(); started != nil && (tree.Started == nil || started.AsTime().Before(tree.GetStarted().AsTime())) {
			tree.Started = started
		}
		tree.Subagents = append(tree.Subagents, proto.CloneOf(a))
	}
	return tree
}

// current returns the live fan-out with its subagents ranked for a listing, or nil when it is empty.
func (f *fanout) current(session string) *agentv1.SpawnTree {
	if len(f.agents) == 0 {
		return nil
	}
	tree := f.tree(session)
	slices.SortStableFunc(tree.Subagents, func(x, y *agentv1.Subagent) int {
		return cmp.Or(cmp.Compare(rankOf(x.GetStatus()), rankOf(y.GetStatus())), cmp.Compare(x.GetDepth(), y.GetDepth()),
			cmp.Compare(x.GetTaskIndex(), y.GetTaskIndex()))
	})
	return tree
}

// events returns the fan-out as the subagent events of an opening snapshot: a subagent in flight as a "spawn_requested" or "start"
// event, and one that ended as a "complete" event, each carrying everything merged into it.
func (f *fanout) events() []*agentv1.WatchResponse {
	out := make([]*agentv1.WatchResponse, 0, len(f.agents))
	for _, a := range f.agents {
		event := proto.CloneOf(a)
		switch status := event.GetStatus(); {
		case status == subagentQueued:
			event.Kind = "spawn_requested"
		case status == subagentRunning:
			event.Kind = "start"
		default:
			event.Kind = "complete"
		}
		out = append(out, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}})
	}
	return out
}

// spawnLabel names a fan-out by the goals of the subagents the reply started itself, or by how many subagents it has.
func spawnLabel(agents []*agentv1.Subagent) string {
	known := map[string]bool{}
	for _, a := range agents {
		known[a.GetId()] = true
	}
	var top []string
	for _, a := range agents {
		if a.GetParentId() == "" || !known[a.GetParentId()] {
			top = append(top, cmp.Or(strs.Line(a.GetGoal()), "Subagent"))
		}
	}
	if len(top) > 0 {
		return strings.Join(top, " · ")
	}
	return strs.Count(len(agents), "subagent")
}

// statusOf returns status lower-cased when it is a known subagent status, and fallback otherwise.
func statusOf(status, fallback string) string {
	if lowered := strings.ToLower(status); slices.Contains(subagentStatuses, lowered) {
		return lowered
	}
	return fallback
}

// finalStatus reports whether status says a subagent ended.
func finalStatus(status string) bool {
	return status != "" && !inFlight(status)
}

// keptStatus returns status when it says a subagent ended, and running otherwise: a late progress event never revives an ended one.
func keptStatus(status string) string {
	if finalStatus(status) {
		return status
	}
	return subagentRunning
}

// inFlight reports whether status says a subagent is still queued or running.
func inFlight(status string) bool {
	return status == subagentRunning || status == subagentQueued
}

// rankOf ranks a subagent status for a listing: running, queued, failed or waiting to resume, out of time or stopped, completed, then
// any other status.
func rankOf(status string) int {
	switch status {
	case subagentRunning:
		return 0
	case subagentQueued:
		return 1
	case subagentFailed, subagentError, subagentWaiting:
		return 2
	case subagentTimeout, subagentInterrupted:
		return 3
	case subagentCompleted:
		return 4
	}
	return 5
}

// fanned merges a subagent event into the fan-out of r, the root run it is published to, and saves the fan-out in the background when
// the event completes the last subagent of a reply that ended. Requires r.mu.
func (a *Agent) fanned(r *run, event *agentv1.Subagent) {
	if tree := r.fanout.apply(event, r.sessionID()); tree != nil {
		a.archive(r, tree)
	}
}

// replied saves the fan-out of r once the reply that started it ended, or marks it to be saved when its last subagent completes.
// Requires r.mu.
func (a *Agent) replied(r *run) {
	if tree := r.fanout.finish(r.sessionID()); tree != nil {
		a.archive(r, tree)
	}
}

// archive saves tree as a saved spawn tree of r's session in the background, outside the run's lock. An agent that is closing saves it
// at once. Requires r.mu.
func (a *Agent) archive(r *run, tree *agentv1.SpawnTree) {
	profile := r.profile
	save := func() {
		if _, err := a.saveTreeIn(profile, tree.GetSessionId(), tree); err != nil {
			log.Debug().Str("session", tree.GetSessionId()).Err(err).Msg("Could not save the subagents of a reply")
		}
	}
	if !a.aside(save) {
		save()
	}
}

// archiveAll saves the fan-out of every run held here with the statuses as they stand, for a server that stops.
func (a *Agent) archiveAll(held []*run) {
	for _, r := range held {
		r.mu.Lock()
		tree := r.fanout.drain(r.sessionID())
		r.mu.Unlock()
		if tree == nil {
			continue
		}
		if _, err := a.saveTree(r, tree.GetSessionId(), tree); err != nil {
			log.Debug().Str("session", tree.GetSessionId()).Err(err).Msg("Could not save the subagents of a reply as icebath stops")
		}
	}
}
