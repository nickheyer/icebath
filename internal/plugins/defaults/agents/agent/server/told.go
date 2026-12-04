package server

import "sync"

// What hears of what the agent does on its own in its sessions as it happens, such as what measures the agent: the replies it sends back
// to work, and how its waits for a failing provider ended
type hearing struct {
	mu        sync.Mutex
	nudged    func(Nudged)
	outlasted func(Outlasted)
	// Each reply footed with the edits of its turn that failed (unmade.go)
	footed func(Footed)
	// Each model request that asked for a faster tier, and how it was served (speed.go)
	sped func(Sped)
	// Each pick of a model a person made, and how far it reached (reach.go)
	switched func(Switched)
	// What became of each reply of the model with nothing in it (empty.go)
	blanked func(Blanked)
}

// A model request that asked for a faster tier
type Sped struct {
	Profile string
	// The tier asked for, fast or ultrafast. And how the request was served, one of the Speed outcomes
	Tier, Outcome string
}

// How a request that asked for a faster tier was served, as Sped names it: at that tier, at the usual one without a word of why, or at the
// usual one after the provider refused the faster for the model on the account
const (
	SpeedServed   = "served"
	SpeedStandard = "standard"
	SpeedRefused  = "refused"
)

// Hands over what hears of each model request that asked for a faster tier, such as what measures the agent
func (a *Agent) Speeding(tell func(Sped)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.sped = tell
}

// A reply the agent sent back to work rather than let it end the reply
type Nudged struct {
	// Profile of the session
	Profile string
	// Why: it only promised work (promise), ended on a next step it announced (trailing), gave a plan in its reasoning alone (plan), ended
	// the work on a fragment (fragment), changed files with no fresh passing check (verify) or a pre_verify hook sent it back (pre_verify)
	Kind string
}

// Kinds of reply sent back to work, as Nudged names them
const (
	NudgePromise  = "promise"
	NudgeTrailing = "trailing"
	NudgePlan     = "plan"
	NudgeFragment = "fragment"
	// Sent back to check the files the turn changed, and by a hook of pre_verify, such as a design pack's
	NudgeVerify = "verify"
	NudgeHook   = "pre_verify"
)

// Hands over what hears of each reply the agent sends back to work, such as what measures the agent
func (a *Agent) Nudging(tell func(Nudged)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.nudged = tell
}

// Tells what hears of it that the session's reply was sent back to work for the reason
func (a *Agent) nudged(r *run, kind string) {
	a.hearing.mu.Lock()
	tell := a.hearing.nudged
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Nudged{Profile: r.profileName(), Kind: kind})
	}
}
