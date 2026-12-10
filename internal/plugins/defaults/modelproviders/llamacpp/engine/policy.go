package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// Minimum and target context windows for local models.
const (
	Floor  = 64 * 1024
	Target = 144 * 1024
)

const (
	// Growth factor between context ladder rungs.
	rungGrowth = 1.5
	// Context fill fraction that triggers automatic window expansion.
	growAt = 0.85
	// Max GPU memory fraction allowed for KV cache when weights spill to system RAM.
	earlyCost = 0.15
	// Minimum decode speed (tok/s) required for automatic context growth.
	speedFloor = 6.0
	// Fixed runtime memory overhead reserved alongside a model.
	Overhead = int64(1.5 * (1 << 30))
	// Microbatch sizes for self-drafting and standard prefill postures.
	draftUbatch   = 512
	prefillUbatch = 2048
	// Tensor override patterns for offloading MoE experts or recurrent FFN weights to CPU.
	expertSpill    = `blk\.\d+\.ffn_.*_exps\.weight=CPU`
	recurrentSpill = `blk\.(%s)\.ffn_.*\.weight=CPU`
	// Maximum speculative draft tokens per step.
	DraftDepth = 3
)

// Ladder generates context window steps from Floor up to trained using rungGrowth.
func Ladder(trained int) []int {
	var rungs []int
	for step := float64(Floor); step < float64(trained); step *= rungGrowth {
		rungs = append(rungs, int(step))
	}
	return append(rungs, trained)
}

// Decision records the chosen context window, spilled bytes, GPU cache placement, and rationale.
type Decision struct {
	Window int
	Spill  int64
	OnGPU  bool
	Reason string
}

func (d *Decision) Spilled() bool {
	return d.Spill > 0
}

// Plan stores a launch Decision or Refusal alongside posture, overhead, and profile.
type Plan struct {
	Decision *Decision
	Refusal  *Refusal
	// Use large prefill batches alongside self-drafting.
	Prefill  bool
	Overhead int64
	Profile  Profile
}

// initial selects the largest context rung fitting entirely on GPU, or Floor (with bounded KV cache) if weights spill to RAM.
func initial(p Profile, b Budget, flash bool, overhead int64) (*Decision, *Refusal) {
	if refusal := Physics(p, b, Floor, flash, overhead); refusal != nil {
		return nil, refusal
	}
	native := p.Trained
	if native == 0 {
		native = Floor
	}
	rungs := Ladder(native)
	need := func(rung int) int64 { return Footprint(p, rung, flash, overhead) }
	best, found := 0, false
	for _, rung := range rungs {
		if need(rung) > b.Usable {
			break
		}
		best, found = rung, true
	}
	var window int
	var reason string
	if found && best >= min(Floor, native) {
		window, reason = best, fmt.Sprintf("largest window fitting on GPU (%dK)", best/1024)
	} else {
		limit := int64(float64(b.Usable) * earlyCost)
		window = min(Floor, native)
		for _, rung := range rungs {
			if rung < window {
				continue
			}
			if ContextBytes(p, rung, flash) > limit || need(rung) > b.Usable+b.RAM {
				break
			}
			window = rung
		}
		reason = fmt.Sprintf("minimum %dK window with weights spilled to RAM", window/1024)
	}
	return &Decision{Window: window, Reason: reason, Spill: max(0, need(window)-b.Usable),
		OnGPU: ContextBytes(p, window, flash)+overhead <= b.Usable}, nil
}

// posture adjusts p's compute buffer rate for the active microbatch and context count.
func posture(p Profile, drafts, prefill bool) Profile {
	ubatch := int64(draftUbatch)
	if prefill || !drafts {
		ubatch = prefillUbatch
	}
	contexts := int64(1)
	if drafts {
		contexts = 2
	}
	p.ComputePerToken = p.ComputeRate * ubatch * contexts
	return p
}

// logits returns GPU logits buffer size in bytes for the vocabulary and posture.
func logits(vocab int64, drafts, prefill bool) int64 {
	v := max(0, vocab)
	switch {
	case drafts && prefill:
		return int64(float64(2048*v*4) * 1.5)
	case drafts:
		return 512 * v * 4 * 2
	}
	return 2048 * v * 4
}

// PlanLaunch chooses the launch window and batch posture for p, honoring asked when it fits.
func PlanLaunch(p Profile, b Budget, drafts bool, fixed int64, asked int) Plan {
	if drafts && p.Scale == 1.0 {
		p.Scale = 1.2
	}
	initials := map[bool]*Decision{}
	candidate := func(prefill bool) Plan {
		at := posture(p, drafts, prefill)
		overhead := fixed + logits(p.Vocab, drafts, prefill)
		decision, refusal := initial(at, b, true, overhead)
		initials[prefill] = decision
		if decision != nil && asked != 0 {
			target := asked
			if p.Trained != 0 {
				target = min(asked, p.Trained)
			}
			if target > decision.Window && Physics(at, b, target, true, overhead) == nil {
				need := Footprint(at, target, true, overhead)
				decision = &Decision{Window: target, Spill: max(0, need-b.Usable), OnGPU: ContextBytes(at, target, true)+overhead <= b.Usable,
					Reason: fmt.Sprintf("requested %dK window", target/1024)}
			}
		}
		return Plan{Decision: decision, Refusal: refusal, Prefill: prefill, Overhead: overhead, Profile: at}
	}
	lean := candidate(false)
	if !drafts {
		return lean
	}
	stacked := candidate(true)
	switch {
	case stacked.Decision == nil:
		return lean
	case lean.Decision == nil:
		return stacked
	case stacked.Decision.Window < lean.Decision.Window:
		return lean
	case !stacked.Decision.Spilled():
		return stacked
	}
	si, li := initials[true], initials[false]
	if asked != 0 && si != nil && li != nil && !si.Spilled() && si.Window >= li.Window && stacked.Decision.Window > si.Window &&
		lean.Decision.Spilled() {
		return stacked
	}
	return lean
}

// FitFree narrows a GPU-resident plan to fit currently free GPU memory without spilling.
func FitFree(plan Plan, p Profile, live Budget, drafts bool, fixed int64) Plan {
	if plan.Decision == nil || plan.Decision.Spilled() {
		return plan
	}
	now := PlanLaunch(p, live, drafts, fixed, 0)
	if now.Decision != nil && !now.Decision.Spilled() {
		if now.Decision.Window >= plan.Decision.Window {
			return plan
		}
		narrowed := *now.Decision
		narrowed.Reason = fmt.Sprintf("%dK fitting within free GPU memory", now.Decision.Window/1024)
		now.Decision = &narrowed
		return now
	}
	floor := Floor
	if p.Trained != 0 {
		floor = min(Floor, p.Trained)
	}
	if plan.Decision.Window <= floor {
		return plan
	}
	plan.Decision = &Decision{Window: floor, OnGPU: true, Reason: fmt.Sprintf("minimum %dK window due to GPU memory used by other programs",
		floor/1024)}
	return plan
}

// Growth describes whether and why a loaded model's context window should expand.
type Growth struct {
	Grow   bool
	Next   int
	Reason string
}

// DecideGrowth checks whether a model should expand its context window to the next rung.
func DecideGrowth(p Profile, b Budget, window, tokens int, speed float64, idle, flash bool) Growth {
	if float64(tokens) < float64(window)*growAt {
		return Growth{Reason: "usage below growth threshold"}
	}
	native := p.Trained
	if native == 0 {
		native = window
	}
	if window >= native {
		return Growth{Reason: "already at native context length"}
	}
	if !idle {
		return Growth{Reason: "server busy, deferring growth until idle"}
	}
	if speed > 0 && speed < speedFloor {
		return Growth{Reason: fmt.Sprintf("decode speed %.1f tok/s is below %.0f tok/s growth floor", speed, speedFloor)}
	}
	next := native
	for _, rung := range Ladder(native) {
		if rung > window {
			next = rung
			break
		}
	}
	if p.Weights+ContextBytes(p, next, flash) > b.Usable+b.RAM {
		return Growth{Reason: "next context rung exceeds available memory"}
	}
	return Growth{Grow: true, Next: next, Reason: fmt.Sprintf("from %dK to %dK", window/1024, next/1024)}
}

// spillBlocks selects the lowest recurrent blocks with FFN weights covering spill.
func spillBlocks(p Profile, spill int64) []int {
	var recurrent []int
	for i, l := range p.Layers {
		if l.Kind == Recurrent {
			recurrent = append(recurrent, i)
		}
	}
	for _, i := range recurrent {
		if _, ok := p.FFN[i]; !ok {
			return recurrent
		}
	}
	var chosen []int
	var covered int64
	for _, i := range recurrent {
		if covered >= spill {
			break
		}
		chosen = append(chosen, i)
		covered += p.FFN[i]
	}
	return chosen
}

// spillOverrides returns llama-server -ot flags to offload MoE experts or recurrent FFN weights to CPU.
func spillOverrides(p Profile, spill int64) []string {
	if p.MoE {
		return []string{"-ot", expertSpill}
	}
	blocks := spillBlocks(p, spill)
	if len(blocks) == 0 {
		return nil
	}
	ids := make([]string, len(blocks))
	for i, b := range blocks {
		ids[i] = strconv.Itoa(b)
	}
	return []string{"-ot", fmt.Sprintf(recurrentSpill, strings.Join(ids, "|"))}
}

// launchArgs builds llama-server CLI flags for the model launch decision.
func launchArgs(p Profile, d *Decision, drafts bool, kind string, depth int, shared, prefill bool) []string {
	args := []string{"-c", strconv.Itoa(d.Window)}
	if drafts {
		args = append(args, "--spec-type", kind, "--spec-draft-n-max", strconv.Itoa(depth), "--backend-sampling",
			"--spec-draft-backend-sampling")
		if prefill {
			args = append(args, "-b", "4096", "-ub", strconv.Itoa(prefillUbatch))
		}
	} else {
		args = append(args, "-b", strconv.Itoa(prefillUbatch), "-ub", strconv.Itoa(prefillUbatch))
	}
	args = append(args, "-ctk", "q8_0", "-ctv", "q8_0", "-fa", "on")
	if d.Spilled() && !shared {
		args = append(args, spillOverrides(p, d.Spill)...)
	}
	return args
}
