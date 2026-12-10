package tools

// Gate describes a tool action that requires user approval.
type Gate struct {
	// Key used to remember the decision for the session or allowlist; defaults to Description.
	Key string
	// Plugin rule that triggered the gate, or empty if none.
	Rule string
	// User-facing label describing why the action was flagged; defaults to Key.
	Description string
	// Command or change preview shown to the user.
	Target string
	// Alternative payload passed to the smart reviewer instead of Target (such as shell-expanded code); defaults to Target.
	Reviewed string
	// Always prompt the user regardless of approval mode, allowlist, or prior answers (e.g., edits to agent instruction files).
	Strict bool
	// Message returned to the model when a scheduled job, one-shot run, or unattended surface blocks the action; uses a generic message if empty.
	Blocked string
	// Components used to build unattended refusal messages (flagged action, category, and suggested alternative); default to Description,
	// "flagged actions", and generic advice.
	Subject, Noun, Advice string
	// Message returned to the model when no user is available to answer; uses a generic message if empty.
	Unanswered string
	// Indicates the action runs user-visible code (e.g., a Python script); auto-allowed in local sessions unless asked remotely or ICEBATH_EXEC_ASK is set.
	Code bool
	// File changes associated with the action for diff-capable surfaces; empty if the action modifies no files.
	Edits []Edit
}

// Edit represents a pending file modification: Before is nil for new files, and After is nil for deletions.
type Edit struct {
	Path          string
	Before, After *string
}

// Refusal explains why a flagged action or command was blocked.
type Refusal struct {
	// Error message returned to the model.
	Message string
	// One-line status summary shown to the user; empty if none.
	Summary string
	// Refusal reason: "denied", "timeout", "cancelled", "blocked", or a rule name.
	Outcome string
	// Optional explanation provided by the user when denying the action.
	Reason string
}

func (r *Refusal) Error() string { return r.Message }

// Verdict records the approval decision for a command.
type Verdict struct {
	// Reason the command cannot run, or nil if allowed.
	Refusal *Refusal
	// Approval context returned to the model when a flagged command runs; empty if unflagged.
	Note string
	// True if explicitly approved by the user, preventing queued user messages from interrupting it.
	User bool
	// True if allowed automatically by policy, skip rules, allowlist, or unflagged command rules.
	Policy bool
	// True if allowed by the smart reviewer.
	Smart bool
}

// Prepared holds a precomputed approval verdict for a call (e.g., when multiple commands in a reply are evaluated together).
type Prepared struct {
	// Cache key (such as command and isolation state); calls with a different key must re-evaluate.
	Key     string
	Verdict Verdict
}
