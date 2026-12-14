// Package firstrun plans and tracks the initial setup steps for icebath.
package firstrun

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Setup modes controlling which steps appear in the first-run flow.
const (
	Quick  = "quick"
	Full   = "full"
	Blank  = "blank"
	Import = "import"
)

// Ways lists setup modes in display order.
var Ways = []string{Quick, Full, Blank, Import}

// Way reports whether word is a valid setup mode.
func Way(word string) bool {
	return slices.Contains(Ways, strings.ToLower(strings.TrimSpace(word)))
}

// Found describes the detected local configuration state for a setup step.
type Found struct {
	Done   bool
	Lacks  bool
	Absent bool
	Said   string
	Offers []string
}

// Step defines a single setup step in the first-run plan.
type Step struct {
	ID      string
	Title   string
	About   string
	Order   int
	Needed  bool
	First   bool
	Ways    []string
	Setting string
	Area    string
	Slash   string
	Here    bool
	Proves  bool
	Found   Found
}

// State represents the completion state of a step in a plan.
type State int

const (
	Hidden State = iota
	Done
	Gone
	Skipped
	Due
)

// Progress persists user progress through the first-run setup flow.
type Progress struct {
	Way      string    `json:"way,omitempty"`
	At       string    `json:"at,omitempty"`
	Skipped  []string  `json:"skipped,omitempty"`
	Gone     []string  `json:"gone,omitempty"`
	Proved   []string  `json:"proved,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
}

// Chosen returns the selected setup mode, defaulting to Quick if unset or unknown.
func (p Progress) Chosen() string {
	if way := strings.ToLower(strings.TrimSpace(p.Way)); Way(way) {
		return way
	}
	return Quick
}

// Choose records the selected setup mode, clearing completion if the mode changed, and marks the flow as started.
func (p *Progress) Choose(way string, now time.Time) {
	prev := p.Chosen()
	p.Way = strings.ToLower(strings.TrimSpace(way))
	if p.Chosen() != prev {
		p.Finished = time.Time{}
	}
	p.start(now)
}

// View records the currently viewed step ID and marks the flow as started.
func (p *Progress) View(id string, now time.Time) {
	p.At = id
	p.start(now)
}

// Skip marks a step as skipped and removes it from Gone.
func (p *Progress) Skip(id string, now time.Time) {
	p.Skipped = with(p.Skipped, id)
	p.Gone = without(p.Gone, id)
	p.start(now)
}

// Unskip clears a step's skipped status and finished timestamp so it becomes Due again.
func (p *Progress) Unskip(id string, now time.Time) {
	p.Skipped = without(p.Skipped, id)
	p.Finished = time.Time{}
	p.start(now)
}

// Go marks a step as visited and removes it from Skipped.
func (p *Progress) Go(id string, now time.Time) {
	p.Gone = with(p.Gone, id)
	p.Skipped = without(p.Skipped, id)
	p.start(now)
}

// Prove records whether a step's verification check succeeded.
func (p *Progress) Prove(id string, worked bool, now time.Time) {
	if worked {
		p.Proved = with(p.Proved, id)
	} else {
		p.Proved = without(p.Proved, id)
	}
	p.start(now)
}

// Finish marks the first-run flow as completed so it no longer auto-opens.
func (p *Progress) Finish(now time.Time) {
	p.start(now)
	if p.Finished.IsZero() {
		p.Finished = now
	}
}

// Again resets skipped, visited, current step, and finished state while preserving Proved checks.
func (p *Progress) Again(now time.Time) {
	p.Skipped, p.Gone, p.At, p.Finished, p.Started = nil, nil, "", time.Time{}, now
}

// Begin marks the flow as started without changing anything else, so a run another window already advanced keeps its place.
func (p *Progress) Begin(now time.Time) {
	p.start(now)
}

// Open reports whether a run has started and not yet finished.
func (p Progress) Open() bool {
	return !p.Started.IsZero() && p.Finished.IsZero()
}

func (p *Progress) start(now time.Time) {
	if p.Started.IsZero() {
		p.Started = now
	}
}

// Row pairs a Step with its computed State and verification status.
type Row struct {
	Step   Step
	State  State
	Proved bool
}

// Plan contains the ordered setup steps and derived first-run state.
type Plan struct {
	Way      string
	Rows     []Row
	Current  string
	Due      bool
	Finished bool
	Needs    []Step
}

// Make builds a sorted Plan from available steps and saved user progress.
func Make(steps []Step, progress Progress) Plan {
	way := progress.Chosen()
	ordered := slices.Clone(steps)
	slices.SortStableFunc(ordered, func(a, b Step) int {
		if a.First != b.First {
			if a.First {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Order, b.Order), strings.Compare(a.ID, b.ID))
	})
	plan := Plan{Way: way}
	incompleteShown := false
	for _, step := range ordered {
		row := Row{Step: step, State: state(step, way, progress), Proved: slices.Contains(progress.Proved, step.ID)}
		if step.Needed && !step.Found.Absent && (!step.Found.Done || step.Found.Lacks) {
			plan.Needs = append(plan.Needs, step)
		}
		if rowPending(row) {
			incompleteShown = true
		}
		plan.Rows = append(plan.Rows, row)
	}
	plan.Finished = !progress.Finished.IsZero() && len(plan.Needs) == 0 && !incompleteShown
	if at, ok := plan.Row(progress.At); ok && at.State == Due {
		plan.Current = at.Step.ID
	} else {
		plan.Current = plan.Next("")
	}
	plan.Due = progress.Finished.IsZero() && plan.Current != "" && (!progress.Started.IsZero() || len(plan.Needs) > 0)
	return plan
}

func state(step Step, way string, progress Progress) State {
	switch {
	case step.Found.Absent || !shown(step, way):
		return Hidden
	case slices.Contains(progress.Skipped, step.ID):
		return Skipped
	case slices.Contains(progress.Gone, step.ID) && !step.Found.Lacks && (step.Found.Done || !step.Needed):
		return Gone
	case step.Found.Done && !step.Found.Lacks:
		return Done
	}
	return Due
}

func shown(step Step, way string) bool {
	switch {
	case way == Full, step.First, step.Needed, slices.Contains(step.Ways, way):
		return true
	case way == Quick:
		return step.Found.Lacks
	}
	return false
}

// Row returns the Row matching id, or false if not found.
func (p Plan) Row(id string) (Row, bool) {
	if id == "" {
		return Row{}, false
	}
	at := slices.IndexFunc(p.Rows, func(r Row) bool { return r.Step.ID == id })
	if at < 0 {
		return Row{}, false
	}
	return p.Rows[at], true
}

// Shown returns all non-hidden rows in display order.
func (p Plan) Shown() []Row {
	return slices.DeleteFunc(slices.Clone(p.Rows), func(r Row) bool { return r.State == Hidden })
}

// Next returns the next Due step ID after the given ID (or the next visible unproved Proves step when no Due steps remain), wrapping around.
func (p Plan) Next(after string) string {
	if len(p.Rows) == 0 {
		return ""
	}
	from := slices.IndexFunc(p.Rows, func(r Row) bool { return r.Step.ID == after }) + 1
	for i := range p.Rows {
		row := p.Rows[(from+i)%len(p.Rows)]
		if row.State == Due && row.Step.ID != after {
			return row.Step.ID
		}
	}
	for i := range p.Rows {
		row := p.Rows[(from+i)%len(p.Rows)]
		if rowUnproved(row) && row.Step.ID != after {
			return row.Step.ID
		}
	}
	return ""
}

func rowUnproved(row Row) bool {
	return (row.State == Done || row.State == Gone) && row.Step.Proves && !row.Proved
}

func rowPending(row Row) bool {
	return row.State == Due || rowUnproved(row)
}

// Left returns all visible rows with State Due.
func (p Plan) Left() []Row {
	return slices.DeleteFunc(p.Shown(), func(r Row) bool { return r.State != Due })
}

func with(ids []string, id string) []string {
	if id == "" || slices.Contains(ids, id) {
		return ids
	}
	return append(slices.Clone(ids), id)
}

func without(ids []string, id string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(each string) bool { return each == id })
}
