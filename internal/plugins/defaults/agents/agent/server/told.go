package server

import "sync"

// hearing holds telemetry callbacks for asynchronous agent lifecycle events.
type hearing struct {
	mu        sync.Mutex
	nudged    func(Nudged)
	outlasted func(Outlasted)
	// Reply footed with failed edits (unmade.go).
	footed func(Footed)
	// Model request that requested a faster speed tier (speed.go).
	sped func(Sped)
	// User model selection outcome (reach.go).
	switched func(Switched)
	// Empty model reply handling outcome (empty.go).
	blanked func(Blanked)
}

// Sped records a model request that asked for a faster speed tier.
type Sped struct {
	Profile string
	// Requested tier ("fast" or "ultrafast") and outcome (Speed* constant).
	Tier, Outcome string
}

// Speed tier fulfillment outcomes for Sped telemetry.
const (
	SpeedServed   = "served"
	SpeedStandard = "standard"
	SpeedRefused  = "refused"
)

// Speeding registers a callback for model requests that asked for a faster tier.
func (a *Agent) Speeding(tell func(Sped)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.sped = tell
}

// Nudged records a reply sent back for another turn instead of ending immediately.
type Nudged struct {
	Profile string
	// Reason kind (Nudge* constant).
	Kind string
}

// Nudge reasons recorded in Nudged.
const (
	NudgePromise  = "promise"
	NudgeTrailing = "trailing"
	NudgePlan     = "plan"
	NudgeFragment = "fragment"
	// Verification check nudge after edits, and pre_verify hook nudge.
	NudgeVerify = "verify"
	NudgeHook   = "pre_verify"
)

// Nudging registers a callback for replies sent back to work.
func (a *Agent) Nudging(tell func(Nudged)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.nudged = tell
}

// nudged emits a Nudged telemetry event for r if a listener is registered.
func (a *Agent) nudged(r *run, kind string) {
	a.hearing.mu.Lock()
	tell := a.hearing.nudged
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Nudged{Profile: r.profileName(), Kind: kind})
	}
}
