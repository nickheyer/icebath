package firstrun

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func steps(found map[string]string) []Step {
	all := []Step{
		{ID: "language", Title: "Language", Order: 10, First: true},
		{ID: "model", Title: "Model", Order: 20, Needed: true, Proves: true},
		{ID: "helpers", Title: "Helper models", Order: 30},
		{ID: "agent", Title: "Agent", Order: 40},
		{ID: "voice", Title: "Voice", Order: 50},
		{ID: "commands", Title: "Where commands run", Order: 60},
		{ID: "tools", Title: "Tools", Order: 70},
		{ID: "chats", Title: "Chat apps", Order: 80},
		{ID: "import", Title: "Another agent's setup", Order: 90, Ways: []string{Import}},
		{ID: "blank", Title: "Blank slate", Order: 95, Ways: []string{Blank}},
		{ID: "background", Title: "Background service", Order: 100, Scope: ScopeHost},
	}
	for i := range all {
		for _, word := range strings.Split(found[all[i].ID], ",") {
			switch word {
			case "done":
				all[i].Found.Done = true
			case "lacks":
				all[i].Found.Lacks = true
			case "absent":
				all[i].Found.Absent = true
			}
		}
	}
	// Reverse input order to verify sorting.
	slices.Reverse(all)
	return all
}

// doneModel is the configuration of the model step that steps finds done.
var doneModel = Step{Found: Found{Done: true}}.Configured()

func shownRows(plan Plan) string {
	var out []string
	for _, row := range plan.Shown() {
		out = append(out, row.Step.ID+"="+[...]string{"hidden", "done", "gone", "skipped", "due"}[row.State])
	}
	return strings.Join(out, " ")
}

func TestThePlanShowsTheStepsOfTheWayStandingAsFoundAndDone(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		found    map[string]string
		progress Progress
		shown    string
		current  string
		due      bool
		finished bool
		needs    string
	}{
		{name: "unconfigured host prompts language then model and opens automatically",
			found: map[string]string{"commands": "done", "background": "absent"},
			shown: "language=due model=due", current: "language", due: true, needs: "model"},
		{name: "quick mode includes enabled features missing config",
			found: map[string]string{"language": "done", "tools": "lacks", "voice": "done"},
			shown: "language=done model=due tools=due", current: "model", due: true, needs: "model"},
		{name: "configured host does not open automatically",
			found: map[string]string{"language": "done", "model": "done"},
			shown: "language=done model=done", current: "model", due: false},
		{name: "resumed run restores previously viewed step",
			found:    map[string]string{"language": "done", "model": "done", "tools": "lacks"},
			progress: Progress{Way: Full, At: "voice", Started: now},
			shown:    "language=done model=done helpers=due agent=due voice=due commands=due tools=due chats=due import=due blank=due background=due",
			current:  "voice", due: true},
		{name: "completed viewed step advances to next due step",
			found:    map[string]string{"language": "done", "model": "done"},
			progress: Progress{Way: Full, At: "model", Started: now, Gone: []string{"helpers"}},
			shown:    "language=done model=done helpers=gone agent=due voice=due commands=due tools=due chats=due import=due blank=due background=due",
			current:  "agent", due: true},
		{name: "finished run that skipped a needed step stays unfinished but not due",
			progress: Progress{Started: now, Finished: now.Add(time.Minute), Skipped: []string{"model"}},
			shown:    "language=due model=skipped", current: "language", due: false, finished: false, needs: "model"},
		{name: "skipped needed step clears due flag while remaining in needs",
			found:    map[string]string{"language": "done"},
			progress: Progress{Started: now, Skipped: []string{"model"}},
			shown:    "language=done model=skipped", current: "", due: false, needs: "model"},
		{name: "visited needed step without config stays due",
			found:    map[string]string{"language": "done"},
			progress: Progress{Started: now, Gone: []string{"model"}},
			shown:    "language=done model=due", current: "model", due: true, needs: "model"},
		{name: "visited step with missing config stays due",
			found:    map[string]string{"language": "done", "model": "done", "tools": "lacks"},
			progress: Progress{Started: now, Gone: []string{"tools"}},
			shown:    "language=done model=done tools=due", current: "tools", due: true},
		{name: "blank mode includes blank step alongside required steps",
			found:    map[string]string{"model": "done"},
			progress: Progress{Way: Blank, Started: now},
			shown:    "language=due model=done blank=due", current: "language", due: true},
		{name: "import mode includes import step",
			found:    map[string]string{"language": "done"},
			progress: Progress{Way: Import},
			shown:    "language=done model=due import=due", current: "model", due: true, needs: "model"},
		{name: "unknown mode falls back to quick",
			found:    map[string]string{"language": "done", "model": "done", "chats": "lacks"},
			progress: Progress{Way: "everything", Started: now},
			shown:    "language=done model=done chats=due", current: "chats", due: true},
		{name: "absent steps stay hidden in full mode",
			found: map[string]string{"language": "done", "model": "done", "background": "absent", "voice": "absent"},
			progress: Progress{Way: Full, Started: now, Proved: []string{"model"}, Bases: map[string]string{"model": doneModel},
				Gone: []string{"helpers", "agent", "commands", "tools", "chats", "import", "blank"}},
			shown:   "language=done model=done helpers=gone agent=gone commands=gone tools=gone chats=gone import=gone blank=gone",
			current: "", due: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan := Make(steps(c.found), c.progress)
			if got := shownRows(plan); got != c.shown {
				t.Errorf("shown %q, want %q", got, c.shown)
			}
			if plan.Current != c.current {
				t.Errorf("current %q, want %q", plan.Current, c.current)
			}
			if plan.Due != c.due {
				t.Errorf("due %v, want %v", plan.Due, c.due)
			}
			if plan.Finished != c.finished {
				t.Errorf("finished %v, want %v", plan.Finished, c.finished)
			}
			var needs []string
			for _, step := range plan.Needs {
				needs = append(needs, step.ID)
			}
			if got := strings.Join(needs, " "); got != c.needs {
				t.Errorf("needs %q, want %q", got, c.needs)
			}
		})
	}
}

func TestTheProgressRecordsWhatThePersonDid(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var p Progress
	if !p.Started.IsZero() {
		t.Fatal("expected zero Started on fresh Progress")
	}
	p.Skip("model", now)
	if p.Started != now || !slices.Equal(p.Skipped, []string{"model"}) {
		t.Fatalf("Skip did not set Started or record skipped step: %+v", p)
	}
	p.Go("model", now.Add(time.Minute))
	if len(p.Skipped) != 0 || !slices.Equal(p.Gone, []string{"model"}) || p.Started != now {
		t.Fatalf("Go did not clear Skipped or record visited step: %+v", p)
	}
	p.Skip("model", now)
	if len(p.Gone) != 0 || !slices.Equal(p.Skipped, []string{"model"}) {
		t.Fatalf("Skip did not clear Gone: %+v", p)
	}
	p.Unskip("model", now)
	p.Prove("model", "first", true, now)
	p.Prove("model", "second", true, now)
	if len(p.Skipped) != 0 || !slices.Equal(p.Proved, []string{"model"}) || p.Bases["model"] != "second" {
		t.Fatalf("Unskip or duplicate Prove failed: %+v", p)
	}
	p.Prove("model", "second", false, now)
	if len(p.Proved) != 0 || p.Bases != nil {
		t.Fatalf("Prove(false) did not remove proved step: %+v", p)
	}
	p.Choose(" Full ", now)
	if p.Chosen() != Full {
		t.Fatalf("Chosen returned %q, want %q", p.Chosen(), Full)
	}
	p.Finish(now.Add(time.Hour))
	p.Finish(now.Add(2 * time.Hour))
	if p.Finished != now.Add(time.Hour) {
		t.Fatalf("second Finish overwrote original timestamp: %v", p.Finished)
	}
	p.Prove("model", doneModel, true, now)
	p.Go("tools", now)
	p.View("tools", now)
	p.Again(now.Add(3 * time.Hour))
	if !p.Finished.IsZero() || len(p.Gone) != 0 || p.At != "" || p.Started != now.Add(3*time.Hour) || !slices.Equal(p.Proved, []string{"model"}) ||
		p.Bases["model"] != doneModel {
		t.Fatalf("Again did not reset state while preserving Proved: %+v", p)
	}
}

func TestNextGoesOnFromTheStepAndAroundFromTheTop(t *testing.T) {
	plan := Make(steps(map[string]string{"language": "done"}), Progress{Way: Full, Gone: []string{"agent"}})
	for _, c := range []struct{ after, want string }{
		{"", "model"}, {"model", "helpers"}, {"helpers", "voice"}, {"background", "model"}, {"unknown", "model"},
	} {
		if got := plan.Next(c.after); got != c.want {
			t.Errorf("Next(%q) = %q, want %q", c.after, got, c.want)
		}
	}
	lone := Make(steps(map[string]string{"language": "done", "model": "done", "tools": "lacks"}), Progress{Proved: []string{"model"},
		Bases: map[string]string{"model": doneModel}})
	if got := lone.Next("tools"); got != "" {
		t.Errorf("Next on sole due step = %q, want empty", got)
	}
	unproved := Make(steps(map[string]string{"language": "done", "model": "done", "tools": "lacks"}), Progress{})
	if got := unproved.Next("tools"); got != "model" {
		t.Errorf("Next with unproved model = %q, want model", got)
	}
	if !Way("Import") || Way("all") {
		t.Error("Way validation returned unexpected results")
	}
}

func TestStepScopeAndHostFiltering(t *testing.T) {
	if (Step{}).Scope != ScopeProfile {
		t.Fatalf("zero Step.Scope = %q, want %q", (Step{}).Scope, ScopeProfile)
	}
	if (Step{}).HostOnly() {
		t.Fatal("zero Step.HostOnly() = true, want false")
	}
	hostStep := Step{ID: "background", Scope: ScopeHost}
	if !hostStep.HostOnly() {
		t.Fatal("ScopeHost Step.HostOnly() = false, want true")
	}

	all := steps(map[string]string{"language": "done", "model": "done"})
	progress := Progress{Way: Full, Started: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}

	localPlan := Make(all, progress)
	if _, ok := localPlan.Row("background"); !ok {
		t.Fatal("expected local plan to retain ScopeHost step passed to Make")
	}

	filtered := slices.DeleteFunc(slices.Clone(all), func(s Step) bool { return s.HostOnly() })
	remotePlan := Make(filtered, progress)
	if _, ok := remotePlan.Row("background"); ok {
		t.Fatal("expected remote plan without ScopeHost step to omit background")
	}
	if remotePlan.Next("blank") != "helpers" {
		t.Fatalf("remotePlan.Next(\"blank\") = %q, want %q", remotePlan.Next("blank"), "helpers")
	}
}

func TestDigestDeterminismAndSensitivity(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	baseSteps := []Step{
		{ID: "language", Order: 10, First: true, Found: Found{Done: true, Said: "English"}},
		{ID: "model", Order: 20, Needed: true, Proves: true, Found: Found{Offers: []string{"anthropic", "openai"}}},
	}
	baseProgress := Progress{
		Way:      Quick,
		At:       "model",
		Skipped:  []string{"voice"},
		Gone:     []string{"helpers"},
		Proved:   []string{"model"},
		Bases:    map[string]string{"model": baseSteps[1].Configured()},
		Started:  now,
		Finished: now.Add(time.Minute),
	}
	basePlan := Make(baseSteps, baseProgress)
	if !basePlan.Rows[1].Proved {
		t.Fatalf("model row is not proved for the configuration it was proved for: %+v", basePlan.Rows[1])
	}
	base := Digest(basePlan, baseProgress)
	if len(base) != 16 {
		t.Fatalf("Digest length = %d, want 16 (%q)", len(base), base)
	}
	for _, r := range base {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			t.Fatalf("Digest %q contains non-lowercase-hex char %q", base, r)
		}
	}

	// Same logical instant in another timezone and nil vs empty slice produce identical digest.
	sameProgress := baseProgress
	sameProgress.Started = now.In(time.FixedZone("EST", -5*3600))
	sameProgress.Finished = baseProgress.Finished.In(time.FixedZone("CET", 3600))
	sameSteps := slices.Clone(baseSteps)
	sameSteps[0].Found.Offers = []string{}
	samePlan := Make(sameSteps, sameProgress)
	if got := Digest(samePlan, sameProgress); got != base {
		t.Fatalf("Digest changed for equivalent timezone/empty-slice state: %q vs %q", got, base)
	}

	mutations := []struct {
		name string
		edit func(steps []Step, p *Progress, plan *Plan)
	}{
		{name: "way", edit: func(_ []Step, p *Progress, _ *Plan) { p.Way = Full }},
		{name: "at", edit: func(_ []Step, p *Progress, _ *Plan) { p.At = "language" }},
		{name: "skipped", edit: func(_ []Step, p *Progress, _ *Plan) { p.Skipped = []string{"tools"} }},
		{name: "gone", edit: func(_ []Step, p *Progress, _ *Plan) { p.Gone = []string{"agent"} }},
		{name: "proved", edit: func(_ []Step, p *Progress, _ *Plan) { p.Proved = nil }},
		{name: "basis", edit: func(_ []Step, p *Progress, _ *Plan) { p.Bases = map[string]string{"model": "another configuration"} }},
		{name: "step.basis", edit: func(s []Step, _ *Progress, _ *Plan) { s[1].Basis = "another credential" }},
		{name: "started", edit: func(_ []Step, p *Progress, _ *Plan) { p.Started = now.Add(time.Second) }},
		{name: "finished", edit: func(_ []Step, p *Progress, _ *Plan) { p.Finished = time.Time{} }},
		{name: "found.done", edit: func(s []Step, _ *Progress, _ *Plan) { s[1].Found.Done = true }},
		{name: "found.lacks", edit: func(s []Step, _ *Progress, _ *Plan) { s[1].Found.Lacks = true }},
		{name: "found.absent", edit: func(s []Step, _ *Progress, _ *Plan) { s[1].Found.Absent = true }},
		{name: "found.said", edit: func(s []Step, _ *Progress, _ *Plan) { s[0].Found.Said = "French" }},
		{name: "found.offers", edit: func(s []Step, _ *Progress, _ *Plan) { s[1].Found.Offers = []string{"anthropic"} }},
		{name: "row.order", edit: func(_ []Step, _ *Progress, plan *Plan) { slices.Reverse(plan.Rows) }},
		{name: "row.state", edit: func(_ []Step, _ *Progress, plan *Plan) { plan.Rows[0].State = Due }},
		{name: "row.proved", edit: func(_ []Step, _ *Progress, plan *Plan) { plan.Rows[0].Proved = true }},
		{name: "row.id", edit: func(_ []Step, _ *Progress, plan *Plan) { plan.Rows[0].Step.ID = "lang" }},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			s := slices.Clone(baseSteps)
			s[1].Found.Offers = slices.Clone(baseSteps[1].Found.Offers)
			p := baseProgress
			p.Skipped = slices.Clone(baseProgress.Skipped)
			p.Gone = slices.Clone(baseProgress.Gone)
			p.Proved = slices.Clone(baseProgress.Proved)
			p.Bases = maps.Clone(baseProgress.Bases)
			plan := Make(s, p)
			m.edit(s, &p, &plan)
			if m.name != "row.order" && m.name != "row.state" && m.name != "row.proved" && m.name != "row.id" {
				plan = Make(s, p)
			}
			if got := Digest(plan, p); got == base {
				t.Errorf("Digest did not change on mutation %s (stayed %q)", m.name, got)
			}
		})
	}

	// Length-prefixed encoding prevents boundary collisions across adjacent strings.
	a := Progress{Skipped: []string{"ab", "c"}}
	b := Progress{Skipped: []string{"a", "bc"}}
	if Digest(Plan{}, a) == Digest(Plan{}, b) {
		t.Fatal("Digest collided across string boundary shift")
	}
}

// TestAnswerAndReadCarryThePlan verifies that a plan sent as a SetupService message is read back with the states, summaries, and
// progress the sender worked out, so a frontend never works a plan out itself.
func TestAnswerAndReadCarryThePlan(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	all := steps(map[string]string{"language": "done", "commands": "lacks", "voice": "absent"})
	// The language step's proof was for another configuration, so only the model's proof holds and only it is sent.
	progress := Progress{Way: Full, At: "helpers", Skipped: []string{"agent"}, Gone: []string{"tools"}, Proved: []string{"model", "language"},
		Bases: map[string]string{"model": Step{}.Configured(), "language": "an earlier configuration"}, Started: now}
	plan := Make(all, progress)

	sent := Answer(plan, progress)
	if sent.GetRevision() != Digest(plan, progress) || sent.GetReady() != (len(plan.Needs) == 0) || sent.GetProgress().GetFinished() != nil {
		t.Fatalf("Answer summary = revision:%q ready:%t finished:%v", sent.GetRevision(), sent.GetReady(), sent.GetProgress().GetFinished())
	}
	gotPlan, gotProgress := Read(sent)
	if gotPlan.Way != plan.Way || gotPlan.Current != plan.Current || gotPlan.Due != plan.Due || gotPlan.Finished != plan.Finished {
		t.Fatalf("Read plan summary = %+v, want %+v", gotPlan, plan)
	}
	if len(gotPlan.Rows) != len(plan.Rows) || len(gotPlan.Needs) != len(plan.Needs) {
		t.Fatalf("Read plan has %d rows and %d needs, want %d and %d", len(gotPlan.Rows), len(gotPlan.Needs), len(plan.Rows), len(plan.Needs))
	}
	for i, row := range plan.Rows {
		got := gotPlan.Rows[i]
		if got.Step.ID != row.Step.ID || got.State != row.State || got.Proved != row.Proved || got.Step.Scope != row.Step.Scope ||
			got.Step.Found.Said != row.Step.Found.Said || got.Step.Needed != row.Step.Needed || got.Step.Proves != row.Step.Proves {
			t.Errorf("Read row %d = %+v, want %+v", i, got, row)
		}
	}
	for i, need := range plan.Needs {
		if gotPlan.Needs[i].ID != need.ID {
			t.Errorf("Read need %d = %q, want %q", i, gotPlan.Needs[i].ID, need.ID)
		}
	}
	if gotProgress.Way != progress.Way || gotProgress.At != progress.At || !gotProgress.Started.Equal(now) || !gotProgress.Finished.IsZero() ||
		!slices.Equal(gotProgress.Skipped, progress.Skipped) || !slices.Equal(gotProgress.Gone, progress.Gone) ||
		!slices.Equal(gotProgress.Proved, []string{"model"}) {
		t.Fatalf("Read progress = %+v, want %+v with only the proofs that hold", gotProgress, progress)
	}
	if Digest(gotPlan, gotProgress) != sent.GetRevision() {
		t.Fatalf("Digest of the plan read back = %q, want the revision sent %q", Digest(gotPlan, gotProgress), sent.GetRevision())
	}
}

// TestAProofHoldsOnlyForTheConfigurationItPassedFor verifies that a passed check stops counting once the step is configured otherwise,
// so setup asks for it again, and counts again once the step is back to what was checked.
func TestAProofHoldsOnlyForTheConfigurationItPassedFor(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	model := func(said, basis string) []Step {
		return []Step{
			{ID: "language", Order: 10, First: true, Found: Found{Done: true}},
			{ID: "model", Order: 20, Needed: true, Proves: true, Basis: basis, Found: Found{Done: true, Said: said}},
		}
	}
	checked := model("New sessions use model-a through Provider.", "")
	var progress Progress
	progress.Prove("model", checked[1].Configured(), true, now)
	progress.Finish(now)
	if plan := Make(checked, progress); !plan.Finished || plan.Current != "" || !plan.Rows[1].Proved {
		t.Fatalf("plan for the checked model = %+v, want finished with the model verified", plan)
	}
	for name, now := range map[string][]Step{
		"another model":      model("New sessions use model-b through Provider.", ""),
		"another credential": model("New sessions use model-a through Provider.", "a new key"),
	} {
		plan := Make(now, progress)
		if plan.Rows[1].Proved || plan.Finished || plan.Current != "model" {
			t.Errorf("%s: plan = %+v, want the model unverified and current", name, plan)
		}
		if proved := Answer(plan, progress).GetProgress().GetProved(); len(proved) != 0 {
			t.Errorf("%s: the plan message says %v passed since configuration", name, proved)
		}
	}
	if plan := Make(checked, progress); !plan.Rows[1].Proved {
		t.Fatalf("the model configured as checked again is not verified: %+v", plan)
	}
}
