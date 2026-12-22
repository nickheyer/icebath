package config

// Task event kinds recorded by the board.
const (
	EventCreated        = "created"
	EventBlocked        = "blocked"
	EventDependency     = "dependency_wait"
	EventPromoted       = "promoted"
	EventClaimRejected  = "claim_rejected"
	EventClaimed        = "claimed"
	EventReclaimed      = "reclaimed"
	EventCompleted      = "completed"
	EventPhantomCards   = "completion_blocked_hallucination"
	EventEmptyResult    = "completion_blocked_empty_result"
	EventGateRefused    = "completion_blocked_gate"
	EventPhantomRefs    = "suspected_hallucinated_references"
	EventBlockLoop      = "block_loop_detected"
	EventReview         = "review_requested"
	EventChanges        = "changes_requested"
	EventPromotedManual = "promoted_manual"
	EventUnblocked      = "unblocked"
	EventReviewReopened = "review_reopened"
	EventStatus         = "status"
	EventInvalidated    = "descendant_invalidated"
	EventSpecified      = "specified"
	EventDecomposed     = "decomposed"
	EventLinked         = "linked"
	EventUnlinked       = "unlinked"
	EventAssigned       = "assigned"
	EventModel          = "model_override_set"
	EventRehomed        = "workspace_set"
	EventReprioritized  = "reprioritized"
	EventEdited         = "edited"
	EventCommented      = "commented"
	EventAttached       = "attached"
	EventDetached       = "attachment_removed"
	EventScheduled      = "scheduled"
	EventWoke           = "woke"
	EventArchived       = "archived"
	EventCleanupShared  = "workspace_cleanup_deferred_shared"
	EventScratchTip     = "tip_scratch_workspace"
	EventHeartbeat      = "heartbeat"
	EventSpawned        = "spawned"
	EventSpawnFailed    = "spawn_failed"
	EventCrashed        = "crashed"
	EventViolation      = "protocol_violation"
	EventTimedOut       = "timed_out"
	EventStale          = "stale"
	EventRateLimited    = "rate_limited"
	EventGaveUp         = "gave_up"
	EventInterrupted    = "interrupted"
	EventResumed        = "resumed"
	EventRecovered      = "recovered"
	EventReconciled     = "reconciled"
	EventNonspawnable   = "skipped_nonspawnable"
	EventGuarded        = "respawn_guarded"
	EventAcceptance     = "pr_acceptance"
	EventImported       = "imported"
	EventGoal           = "goal_verdict"
	EventDeleted        = "deleted"
)

// EventKinds lists all recorded task event kinds in display order.
var EventKinds = []string{EventCreated, EventBlocked, EventDependency, EventPromoted, EventClaimRejected, EventClaimed, EventReclaimed,
	EventCompleted, EventPhantomCards, EventEmptyResult, EventGateRefused, EventPhantomRefs, EventBlockLoop, EventReview, EventChanges,
	EventPromotedManual, EventUnblocked, EventReviewReopened, EventStatus, EventInvalidated, EventSpecified, EventDecomposed, EventLinked,
	EventUnlinked, EventAssigned, EventModel, EventRehomed, EventReprioritized, EventEdited, EventCommented, EventAttached, EventDetached,
	EventScheduled, EventWoke, EventArchived, EventCleanupShared, EventScratchTip, EventHeartbeat, EventSpawned, EventSpawnFailed,
	EventCrashed, EventViolation, EventTimedOut, EventStale, EventRateLimited, EventGaveUp, EventInterrupted, EventResumed,
	EventRecovered, EventReconciled, EventNonspawnable, EventGuarded, EventAcceptance, EventImported, EventGoal, EventDeleted}

// EventAbout holds the title and the meaning of each event kind, keyed by kind.
var EventAbout = map[string][2]string{
	EventCreated:        {"Created", "The task was added to the board."},
	EventBlocked:        {"Blocked", "The task was blocked and waits on a person, another task, a capability, or a retry."},
	EventDependency:     {"Waiting on parents", "The task went back to todo until its parent tasks are done."},
	EventPromoted:       {"Promoted", "The task became ready because its parent tasks finished."},
	EventClaimRejected:  {"Claim refused", "A worker's claim was refused because a parent task is not done, so the task went back to todo."},
	EventClaimed:        {"Claimed", "A worker claimed the task and opened an attempt."},
	EventReclaimed:      {"Reclaimed", "The open attempt was stopped and the task went back to its queue."},
	EventCompleted:      {"Completed", "The task was marked done."},
	EventPhantomCards:   {"Unknown tasks refused", "A completion that named created tasks which do not exist was refused."},
	EventEmptyResult:    {"Empty result refused", "A completion without a result or a summary was refused."},
	EventGateRefused:    {"Gate refused", "A completion was refused because the verifier gate did not pass."},
	EventPhantomRefs:    {"Unknown task mentions", "A completion summary mentioned task IDs that do not exist."},
	EventBlockLoop:      {"Block loop", "The task kept going between blocked and ready, so it went to triage."},
	EventReview:         {"Review requested", "The task went to review."},
	EventChanges:        {"Changes requested", "A reviewer sent the task back to its implementer with changes to make."},
	EventPromotedManual: {"Promoted by hand", "Someone moved the task to ready."},
	EventUnblocked:      {"Unblocked", "The task left blocked or scheduled and went back to work."},
	EventReviewReopened: {"Review reopened", "The task left review and went back for changes."},
	EventStatus:         {"Status changed", "The task moved to another column."},
	EventInvalidated:    {"Reset by a reopened parent", "A parent task was reopened, so this task went back to todo."},
	EventSpecified:      {"Specified", "The helper model wrote up the task."},
	EventDecomposed:     {"Split", "The helper model split the task into subtasks."},
	EventLinked:         {"Linked", "A dependency between two tasks was added."},
	EventUnlinked:       {"Unlinked", "A dependency between two tasks was removed."},
	EventAssigned:       {"Assigned", "The task's assignee was set."},
	EventModel:          {"Model set", "The task's model, provider, or reasoning effort changed."},
	EventRehomed:        {"Workspace set", "The task's workspace changed."},
	EventReprioritized:  {"Priority changed", "The task's priority changed."},
	EventEdited:         {"Edited", "The task's title, details, or result changed."},
	EventCommented:      {"Commented", "Someone added a comment to the task."},
	EventAttached:       {"File attached", "A file was attached to the task."},
	EventDetached:       {"File removed", "An attachment was removed from the task."},
	EventScheduled:      {"Scheduled", "The task waits for a wake time or a manual unblock."},
	EventWoke:           {"Woke", "A scheduled task reached its wake time."},
	EventArchived:       {"Archived", "The task left the board and can be reopened."},
	EventCleanupShared:  {"Cleanup deferred", "The workspace was kept because another unfinished task may still use it."},
	EventScratchTip:     {"Scratch workspace", "The worker was told its scratch workspace is deleted when the task completes."},
	EventHeartbeat:      {"Heartbeat", "The worker reported that it is still working."},
	EventSpawned:        {"Worker started", "A worker session started on the task."},
	EventSpawnFailed:    {"Worker did not start", "A worker session could not start."},
	EventCrashed:        {"Crashed", "The worker stopped unexpectedly."},
	EventViolation:      {"Protocol violation", "The worker ended without returning the task with a board tool."},
	EventTimedOut:       {"Timed out", "The attempt ran past its time limit."},
	EventStale:          {"Stale", "The attempt stopped sending heartbeats."},
	EventRateLimited:    {"Rate limited", "The provider rate limited the worker, so the task went back to ready."},
	EventGaveUp:         {"Gave up", "The task failed too many times in a row and was blocked."},
	EventInterrupted:    {"Interrupted", "icebath stopped while the attempt was open."},
	EventResumed:        {"Resumed", "An interrupted attempt continued in its worker session."},
	EventRecovered:      {"Recovered", "The worker retried in the same session after a model failure."},
	EventReconciled:     {"Reconciled", "A running task without a live attempt went back to its queue."},
	EventNonspawnable:   {"Not startable", "The assignee cannot run workers, so the task was skipped."},
	EventGuarded:        {"Held back", "A guard kept the task from starting again right away."},
	EventAcceptance:     {"Pull request check", "The task's pull request was checked against its completion contract."},
	EventImported:       {"Imported", "The task arrived with a board import."},
	EventGoal:           {"Goal verdict", "The goal judge ruled on the task's progress."},
	EventDeleted:        {"Deleted", "The archived task was deleted from the board with all its events, which this event stands in for."},
}
