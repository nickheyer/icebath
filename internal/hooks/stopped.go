package hooks

// Why a reply was stopped from outside before it ended, as agent_loop_stopped names it in invalidation_reason
const (
	// A person stopped it: /stop, the stop key of a window, the stop of a chat app or of an editor
	StopAsked = "stop_command"
	// A message sent while it ran stopped it to be answered next, as the session's settings have a message do
	StopInterrupted = "interrupt_message"
	// The window or the chat app left the session for a new one
	StopNewSession = "new_command"
	// The session was closed while it ran
	StopClosed = "session_closed"
	// icebath was paused, which stops every reply
	StopPaused = "pause"
	// icebath stopped
	StopShutdown = "shutdown"
	// The run that asked for the reply was cancelled, such as a scheduled job removed or one past the time it may take
	StopRunCancelled = "run_cancelled"
	// It asked for an approval or an answer in a run nobody watches
	StopUnattended = "unattended"
	// It was cancelled by what started it, for no cause it named
	StopCancelled = "cancelled"
)

// Words of each cause, as a person reads why the reply stopped
var stopReasons = map[string]string{
	StopAsked:        "Stop requested",
	StopInterrupted:  "Interrupted by a new message",
	StopNewSession:   "Session reset requested",
	StopClosed:       "Session ended while the turn was running",
	StopPaused:       "icebath was paused",
	StopShutdown:     "icebath shutting down",
	StopRunCancelled: "The run that asked for the reply was cancelled",
	StopUnattended:   "The agent asked something nobody was there to answer",
	StopCancelled:    "The reply was cancelled",
}

// Why a reply stopped, in words, for the cause it stopped for; the cause itself for one icebath does not know
func StopReason(cause string) string {
	if reason, ok := stopReasons[cause]; ok {
		return reason
	}
	return cause
}

// A reply of a session stopped from outside before it ended, with why; what the person sent meanwhile is answered next
type LoopStopped struct {
	// Key of the chat the session talks to, the session itself where no chat does
	SessionKey string `json:"session_key"`
	Session    string `json:"session_id"`
	Platform   string `json:"platform"`
	// Turn and task that were stopped, empty for a reply stopped before its turn began
	Turn string `json:"turn_id"`
	Task string `json:"task_id"`
	// Why it stopped, in words, and as one of the causes, such as stop_command
	Reason       string `json:"reason"`
	Invalidation string `json:"invalidation_reason"`
}

func (LoopStopped) Point() string { return AgentLoopStopped }

func (l LoopStopped) call() string { return l.Turn }
