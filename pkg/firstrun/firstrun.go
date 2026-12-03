// Package firstrun is the plan of the first run of icebath: which steps of setting it up a person is shown, which of them this computer
// and profile have done already, which the person skipped or went through, the step in view, and whether the first run opens by itself.
// It reads nothing: the steps come with what their features found, and the progress with what the person did, as it is kept
package firstrun

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Ways through the first run, which decide the steps it shows
const (
	// The language, what icebath needs to work, and what is on but lacks something
	Quick = "quick"
	// Every step
	Full = "full"
	// What icebath needs, and the blank slate that turns off all but the basics
	Blank = "blank"
	// What icebath needs, and bringing in the setup of another agent program
	Import = "import"
)

// Ways in the order the first run offers them
var Ways = []string{Quick, Full, Blank, Import}

// Whether the word names a way through the first run
func Way(word string) bool {
	return slices.Contains(Ways, strings.ToLower(strings.TrimSpace(word)))
}

// What a feature found of its step on this computer and profile, read without sending anything anywhere
type Found struct {
	// The step is set up here already, such as a model of new sessions that a key reaches
	Done bool
	// The feature is on and lacks something to work, such as a web search with no key
	Lacks bool
	// The step does not apply here, such as the keys of a terminal icebath knows nothing of
	Absent bool
	// What was found, one line a person reads: "OpenAI's key is in the environment"
	Said string
	// What was found that the step can take, each a phrase: "the key OPENAI_API_KEY", "the sign-in of Claude Code"
	Offers []string
}

// One step of setting icebath up, as its feature offers it
type Step struct {
	// Unique among the steps, such as model; /setup <id> opens it
	ID string
	// What the step sets up, as the first run lists it: "Model"
	Title string
	// What it is for, a sentence
	About string
	// Place among the steps, lowest first
	Order int
	// The agent does not work without it: the first run opens while it is not done, every way shows it, Doctor names it
	Needed bool
	// Asked before every other step, as the language is
	First bool
	// Shown in these ways besides the full one, such as the import step in the way that brings another agent's setup
	Ways []string
	// What opens the page of the step: the key of a setting changed with its own control, else the section of the settings menu, else the
	// slash line of a screen of the app
	Setting, Area, Slash string
	// Of the computer the window runs on rather than of the profile, read by the window
	Here bool
	// The step can be tried, such as a model asked for one word, which the person is shown before the step is said to work
	Proves bool
	Found  Found
}

// How a step stands in the plan
type State int

const (
	// Not shown in the way chosen, or it does not apply here
	Hidden State = iota
	// Set up here already
	Done
	// The person went through its page
	Gone
	// The person skipped it
	Skipped
	// Waiting for the person
	Due
)

// What the person did of the first run, kept for the profile
type Progress struct {
	// Way chosen, the quick one when empty
	Way string `json:"way,omitempty"`
	// Step in view when the person last moved, which an interrupted run comes back to
	At string `json:"at,omitempty"`
	// Steps the person skipped, went through, and tried with success
	Skipped []string `json:"skipped,omitempty"`
	Gone    []string `json:"gone,omitempty"`
	Proved  []string `json:"proved,omitempty"`
	// When the first run started and when it ended, zero for not yet
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
}

// Way the progress follows, the quick one when it names none it knows
func (p Progress) Chosen() string {
	if way := strings.ToLower(strings.TrimSpace(p.Way)); Way(way) {
		return way
	}
	return Quick
}

// Takes the way, the first run starting now when it had not
func (p *Progress) Choose(way string, now time.Time) {
	p.Way = strings.ToLower(strings.TrimSpace(way))
	p.start(now)
}

// Records the step in view, the first run starting now when it had not
func (p *Progress) View(id string, now time.Time) {
	p.At = id
	p.start(now)
}

// Records that the person skipped the step
func (p *Progress) Skip(id string, now time.Time) {
	p.Skipped = with(p.Skipped, id)
	p.Gone = without(p.Gone, id)
	p.start(now)
}

// Takes a skip back, the step waiting again
func (p *Progress) Unskip(id string, now time.Time) {
	p.Skipped = without(p.Skipped, id)
	p.start(now)
}

// Records that the person went through the step's page
func (p *Progress) Go(id string, now time.Time) {
	p.Gone = with(p.Gone, id)
	p.Skipped = without(p.Skipped, id)
	p.start(now)
}

// Records whether a try of the step worked
func (p *Progress) Prove(id string, worked bool, now time.Time) {
	if worked {
		p.Proved = with(p.Proved, id)
	} else {
		p.Proved = without(p.Proved, id)
	}
	p.start(now)
}

// Ends the first run, which never opens by itself again
func (p *Progress) Finish(now time.Time) {
	p.start(now)
	if p.Finished.IsZero() {
		p.Finished = now
	}
}

// Starts the first run over: nothing skipped or gone through, the tries kept as they stand
func (p *Progress) Again(now time.Time) {
	p.Skipped, p.Gone, p.At, p.Finished, p.Started = nil, nil, "", time.Time{}, now
}

func (p *Progress) start(now time.Time) {
	if p.Started.IsZero() {
		p.Started = now
	}
}

// One step in the plan and how it stands
type Row struct {
	Step  Step
	State State
	// A try of the step worked since it was last set up
	Proved bool
}

// What the first run shows now
type Plan struct {
	Way  string
	Rows []Row
	// Step in view, empty when none waits
	Current string
	// The first run opens by itself: it is not finished, and it started already or a step icebath needs is not done
	Due bool
	// The person ended the first run
	Finished bool
	// Steps icebath needs that are not done, in their order, whatever the way and whatever the person skipped
	Needs []Step
}

// Plan of the steps as the progress stands: every step in its order, the first ones before the rest, each shown or hidden by the way and
// standing as what was found and what the person did say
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
	plan := Plan{Way: way, Finished: !progress.Finished.IsZero()}
	for _, step := range ordered {
		row := Row{Step: step, State: state(step, way, progress), Proved: slices.Contains(progress.Proved, step.ID)}
		if step.Needed && !step.Found.Absent && !step.Found.Done {
			plan.Needs = append(plan.Needs, step)
		}
		plan.Rows = append(plan.Rows, row)
	}
	if at, ok := plan.Row(progress.At); ok && at.State == Due {
		plan.Current = at.Step.ID
	} else {
		plan.Current = plan.Next("")
	}
	plan.Due = !plan.Finished && plan.Current != "" && (!progress.Started.IsZero() || len(plan.Needs) > 0)
	return plan
}

// How the step stands in the way, as what was found and what the person did say: a step gone through that still lacks something, or that
// icebath needs and is still not set up, waits again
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

// Whether the way shows the step: every way the first steps and those icebath needs, the full way every step, the quick way those that
// lack something too, and any way that names the step
func shown(step Step, way string) bool {
	switch {
	case way == Full, step.First, step.Needed, slices.Contains(step.Ways, way):
		return true
	case way == Quick:
		return step.Found.Lacks
	}
	return false
}

// Row of the step, false when the plan has none of the id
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

// Rows the way shows, in their order
func (p Plan) Shown() []Row {
	return slices.DeleteFunc(slices.Clone(p.Rows), func(r Row) bool { return r.State == Hidden })
}

// First step that waits after the one of the id, then from the top; empty when none waits but that one
func (p Plan) Next(after string) string {
	from := slices.IndexFunc(p.Rows, func(r Row) bool { return r.Step.ID == after }) + 1
	for i := range p.Rows {
		row := p.Rows[(from+i)%len(p.Rows)]
		if row.State == Due && row.Step.ID != after {
			return row.Step.ID
		}
	}
	return ""
}

// Steps the way shows that still wait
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
