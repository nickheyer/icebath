package hooks

import "sync"

// Standard invalidation_reason values for agent_loop_stopped events.
const (
	// User-initiated stop via /stop, keyboard shortcut, chat command, or editor action.
	StopAsked = "stop_command"
	// Interrupted by a newer incoming message per session settings.
	StopInterrupted = "interrupt_message"
	// Client or chat switched to a new session.
	StopNewSession = "new_command"
	// Session closed while the turn was running.
	StopClosed = "session_closed"
	// icebath paused all active turns.
	StopPaused = "pause"
	// icebath is shutting down.
	StopShutdown = "shutdown"
	// Caller cancelled the run (for example, a deleted or timed-out scheduled job).
	StopRunCancelled = "run_cancelled"
	// Turn required interactive approval or input in an unattended run.
	StopUnattended = "unattended"
	// Caller cancelled the turn without a specific reason.
	StopCancelled = "cancelled"
	// Session turn lease was lost or taken over by another process.
	StopLeaseLost = "session_turn_lease_lost"
	// Liveness watchdog stopped the turn after exceeding the stall timeout and released its lease.
	StopStalled = "turn_liveness_watchdog"
)

// Human-readable descriptions for standard stop reasons.
var stopReasons = sync.OnceValue(func() map[string]string {
	return map[string]string{
		StopAsked:        "Stop requested",
		StopInterrupted:  "Interrupted by a new message",
		StopNewSession:   "Session reset requested",
		StopClosed:       "Session ended while the turn was running",
		StopPaused:       "icebath was paused",
		StopShutdown:     "icebath shutting down",
		StopRunCancelled: "The run requesting the reply was cancelled",
		StopUnattended:   "The agent requested input in an unattended run",
		StopCancelled:    "The reply was cancelled",
		StopLeaseLost:    "The turn lost its session lease",
		StopStalled:      "The turn timed out without making progress",
	}
})

// StopReason returns a human-readable explanation for cause, or cause itself if unknown.
func StopReason(cause string) string {
	if reason, ok := stopReasons()[cause]; ok {
		return reason
	}
	return cause
}

// LoopStopped is emitted when an active turn is halted externally before completion.
type LoopStopped struct {
	// Routing key for the chat, or the session ID if unattached.
	SessionKey string `json:"session_key"`
	Session    string `json:"session_id"`
	Platform   string `json:"platform"`
	// Interrupted turn and task IDs, or empty if halted before the turn started.
	Turn string `json:"turn_id"`
	Task string `json:"task_id"`
	// Human-readable stop reason and canonical invalidation_reason code.
	Reason       string `json:"reason"`
	Invalidation string `json:"invalidation_reason"`
}

func (LoopStopped) Point() string { return AgentLoopStopped }

func (l LoopStopped) call() string { return l.Turn }
