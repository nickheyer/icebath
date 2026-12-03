package config

// Kinds of event a task records, by the names alpha's board gives them, with the ones this board adds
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
)

// EventKinds lists every kind of event a task records, in the order above.
var EventKinds = []string{EventCreated, EventBlocked, EventDependency, EventPromoted, EventClaimRejected, EventClaimed, EventReclaimed,
	EventCompleted, EventPhantomCards, EventEmptyResult, EventGateRefused, EventPhantomRefs, EventBlockLoop, EventReview, EventChanges,
	EventPromotedManual, EventUnblocked, EventReviewReopened, EventStatus, EventInvalidated, EventSpecified, EventDecomposed, EventLinked,
	EventUnlinked, EventAssigned, EventModel, EventRehomed, EventReprioritized, EventEdited, EventCommented, EventAttached, EventDetached,
	EventScheduled, EventWoke, EventArchived, EventCleanupShared, EventScratchTip, EventHeartbeat, EventSpawned, EventSpawnFailed,
	EventCrashed, EventViolation, EventTimedOut, EventStale, EventRateLimited, EventGaveUp, EventInterrupted, EventResumed,
	EventRecovered, EventReconciled, EventNonspawnable, EventGuarded, EventAcceptance, EventImported, EventGoal}
