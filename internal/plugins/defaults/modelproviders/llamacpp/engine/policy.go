package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// The window every model is given at the least, and the one a model aims for once it fits
const (
	Floor  = 64 * 1024
	Target = 144 * 1024
)

const (
	// Each rung of windows past the floor is half as large again as the one below it
	rungGrowth = 1.5
	// Share of the window a session fills before its model is given the next rung
	growAt = 0.85
	// Share of the graphics' memory the cache may take while the weights spill to the computer's memory
	earlyCost = 0.15
	// Tokens a second below which a window grows no more and the session is compressed instead
	speedFloor = 6.0
	// Bytes the runtime itself holds beside a model
	Overhead = int64(1.5 * (1 << 30))
	// Microbatch of a model that drafts tokens of its own, and of one that reads prompts in large batches
	draftUbatch   = 512
	prefillUbatch = 2048
	// Override moving the experts' weights to the computer's memory, and the one moving the feed forward weights of recurrent blocks
	expertSpill    = `blk\.\d+\.ffn_.*_exps\.weight=CPU`
	recurrentSpill = `blk\.(%s)\.ffn_.*\.weight=CPU`
	// Tokens a model that predicts several drafts ahead, unless its catalog entry says otherwise
	DraftDepth = 3
)

// Windows from the floor up, each half as large again, the trained window last
func Ladder(trained int) []int {
	var rungs []int
	for step := float64(Floor); step < float64(trained); step *= rungGrowth {
		rungs = append(rungs, int(step))
	}
	return append(rungs, trained)
}

// The window a model is launched with, the bytes of its weights that spill to the computer's memory, and whether its cache stays on the
// graphics
type Decision struct {
	Window int
	Spill  int64
	OnGPU  bool
	Reason string
}

func (d *Decision) Spilled() bool {
	return d.Spill > 0
}

// The window a model is launched with or why it is refused, the posture it reads prompts at, the overhead it was priced with and the
// profile it priced
type Plan struct {
	Decision *Decision
	Refusal  *Refusal
	// Read prompts in large batches beside drafting tokens of its own
	Prefill  bool
	Overhead int64
	Profile  Profile
}

// Launch window as the largest rung that leaves no weights spilled, otherwise the floor with the cache held to a share of the graphics'
// memory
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
		window, reason = best, fmt.Sprintf("the largest window that fits on the graphics, %dK", best/1024)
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
		reason = fmt.Sprintf("the floor of %dK, with weights spilled to the computer's memory", window/1024)
	}
	return &Decision{Window: window, Reason: reason, Spill: max(0, need(window)-b.Usable),
		OnGPU: ContextBytes(p, window, flash)+overhead <= b.Usable}, nil
}

// Profile at one posture: the compute buffers of the window scaled by the microbatch and the contexts it keeps
func posture(p Profile, drafts, prefill bool) Profile {
	ubatch := int64(draftUbatch)
	if prefill || !drafts {
		ubatch = prefillUbatch
	}
	contexts := int64(1)
	if drafts {
		contexts = 2
	}
	p.ComputePerToken = windowCompute[p.Architecture] * ubatch * contexts
	return p
}

// Bytes of the logits buffer on the graphics at the posture, from the vocabulary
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

// Window first, then the posture prompts are read at, both priced at the window. A window asked for, such as one a session grew to or the
// settings give, taken where the computer holds it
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
					Reason: fmt.Sprintf("the window asked for, %dK", target/1024)}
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

// A plan that leaves no weights spilled, narrowed to the window the memory free now holds beside other programs, never below the floor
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
		narrowed.Reason = fmt.Sprintf("%dK, which fits beside the graphics memory other programs hold", now.Decision.Window/1024)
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
	plan.Decision = &Decision{Window: floor, OnGPU: true, Reason: fmt.Sprintf("the floor of %dK, as other programs hold most of the graphics "+
		"memory", floor/1024)}
	return plan
}

// What the end of a request decides of a model's window: grow it to the next rung, hold it, or leave the session to its compression
type Growth struct {
	Grow   bool
	Next   int
	Reason string
}

// Whether a session of the tokens on a model at the window grows it: past the share it grows at, below its trained window, the server
// idle, its speed above the floor where measured, and the next rung within the computer's memory
func DecideGrowth(p Profile, b Budget, window, tokens int, speed float64, idle, flash bool) Growth {
	if float64(tokens) < float64(window)*growAt {
		return Growth{Reason: "the session fills less of the window than it grows at"}
	}
	native := p.Trained
	if native == 0 {
		native = window
	}
	if window >= native {
		return Growth{Reason: "the model is at the window it was trained for"}
	}
	if !idle {
		return Growth{Reason: "the server is busy, so the window grows once it is idle"}
	}
	if speed > 0 && speed < speedFloor {
		return Growth{Reason: fmt.Sprintf("the model writes %.1f tokens a second, below the %.0f a larger window keeps", speed, speedFloor)}
	}
	next := native
	for _, rung := range Ladder(native) {
		if rung > window {
			next = rung
			break
		}
	}
	if p.Weights+ContextBytes(p, next, flash) > b.Usable+b.RAM {
		return Growth{Reason: "the next window does not fit this computer"}
	}
	return Growth{Grow: true, Next: next, Reason: fmt.Sprintf("from %dK to %dK", window/1024, next/1024)}
}

// Fewest of the lowest recurrent blocks whose feed forward bytes cover the spill, every one when their bytes are not known or fall short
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

// Overrides moving the experts' weights, or those of recurrent blocks, to the computer's memory, so attention and the cache stay on the
// graphics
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

// The server's flags of a model at the decision: its window, its batches, the drafting of its own tokens, the cache in q8_0 under flash
// attention, and on discrete graphics the weights that spill placed on the computer's memory
func launchArgs(p Profile, d *Decision, drafts bool, depth int, shared, prefill bool) []string {
	args := []string{"-c", strconv.Itoa(d.Window)}
	if drafts {
		args = append(args, "--spec-type", "draft-mtp", "--spec-draft-n-max", strconv.Itoa(depth), "--backend-sampling",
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
