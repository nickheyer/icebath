package firstrun

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The steps of the case: every step icebath offers, each found as the case says: done, lacks, absent, or nothing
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
		{ID: "keys", Title: "Your terminal's keys", Order: 100, Here: true},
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
	// The order they are handed in is not the order they are shown in
	slices.Reverse(all)
	return all
}

// Ids of the rows the plan shows, each with how it stands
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
		{name: "a computer with nothing set up asks the language first, then the model, and opens by itself",
			found: map[string]string{"commands": "done", "keys": "absent"},
			shown: "language=due model=due", current: "language", due: true, needs: "model"},
		{name: "the quick way shows what is on and lacks something",
			found: map[string]string{"language": "done", "tools": "lacks", "voice": "done"},
			shown: "language=done model=due tools=due", current: "model", due: true, needs: "model"},
		{name: "a computer whose model a key reaches and whose language was chosen does not open by itself",
			found: map[string]string{"language": "done", "model": "done"},
			shown: "language=done model=done", due: false},
		{name: "an interrupted first run comes back where it was, whatever is done",
			found:    map[string]string{"language": "done", "model": "done", "tools": "lacks"},
			progress: Progress{Way: Full, At: "voice", Started: now},
			shown:    "language=done model=done helpers=due agent=due voice=due commands=due tools=due chats=due import=due blank=due keys=due",
			current:  "voice", due: true},
		{name: "a step in view that was set up since moves on to the next that waits",
			found:    map[string]string{"language": "done", "model": "done"},
			progress: Progress{Way: Full, At: "model", Started: now, Gone: []string{"helpers"}},
			shown:    "language=done model=done helpers=gone agent=due voice=due commands=due tools=due chats=due import=due blank=due keys=due",
			current:  "agent", due: true},
		{name: "a finished first run never opens by itself again, though the model is not set up",
			progress: Progress{Started: now, Finished: now.Add(time.Minute), Skipped: []string{"model"}},
			shown:    "language=due model=skipped", current: "language", due: false, finished: true, needs: "model"},
		{name: "a skipped step waits no more but icebath still needs it",
			found:    map[string]string{"language": "done"},
			progress: Progress{Started: now, Skipped: []string{"model"}},
			shown:    "language=done model=skipped", current: "", due: false, needs: "model"},
		{name: "a step icebath needs gone through but still not set up waits again, and is still needed",
			found:    map[string]string{"language": "done"},
			progress: Progress{Started: now, Gone: []string{"model"}},
			shown:    "language=done model=due", current: "model", due: true, needs: "model"},
		{name: "a step gone through that still lacks something waits again",
			found:    map[string]string{"language": "done", "model": "done", "tools": "lacks"},
			progress: Progress{Started: now, Gone: []string{"tools"}},
			shown:    "language=done model=done tools=due", current: "tools", due: true},
		{name: "the blank way shows the blank slate beside what icebath needs",
			found:    map[string]string{"model": "done"},
			progress: Progress{Way: Blank, Started: now},
			shown:    "language=due model=done blank=due", current: "language", due: true},
		{name: "the import way shows bringing in another agent's setup",
			found:    map[string]string{"language": "done"},
			progress: Progress{Way: Import},
			shown:    "language=done model=due import=due", current: "model", due: true, needs: "model"},
		{name: "a way that is none of them is the quick way",
			found:    map[string]string{"language": "done", "model": "done", "chats": "lacks"},
			progress: Progress{Way: "everything", Started: now},
			shown:    "language=done model=done chats=due", current: "chats", due: true},
		{name: "a step that does not apply here is never shown, in the full way either",
			found:    map[string]string{"language": "done", "model": "done", "keys": "absent", "voice": "absent"},
			progress: Progress{Way: Full, Started: now, Gone: []string{"helpers", "agent", "commands", "tools", "chats", "import", "blank"}},
			shown:    "language=done model=done helpers=gone agent=gone commands=gone tools=gone chats=gone import=gone blank=gone",
			current:  "", due: false},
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
		t.Fatal("a new progress has started")
	}
	p.Skip("model", now)
	if p.Started != now || !slices.Equal(p.Skipped, []string{"model"}) {
		t.Fatalf("a skip did not start the run or was not kept: %+v", p)
	}
	p.Go("model", now.Add(time.Minute))
	if len(p.Skipped) != 0 || !slices.Equal(p.Gone, []string{"model"}) || p.Started != now {
		t.Fatalf("going through a skipped step did not take the skip back: %+v", p)
	}
	p.Skip("model", now)
	if len(p.Gone) != 0 || !slices.Equal(p.Skipped, []string{"model"}) {
		t.Fatalf("skipping a step gone through did not leave it skipped alone: %+v", p)
	}
	p.Unskip("model", now)
	p.Prove("model", true, now)
	p.Prove("model", true, now)
	if len(p.Skipped) != 0 || !slices.Equal(p.Proved, []string{"model"}) {
		t.Fatalf("an unskip or a try was not kept once: %+v", p)
	}
	p.Prove("model", false, now)
	if len(p.Proved) != 0 {
		t.Fatalf("a try that failed left the step proved: %+v", p)
	}
	p.Choose(" Full ", now)
	if p.Chosen() != Full {
		t.Fatalf("the way chosen is %q", p.Chosen())
	}
	p.Finish(now.Add(time.Hour))
	p.Finish(now.Add(2 * time.Hour))
	if p.Finished != now.Add(time.Hour) {
		t.Fatalf("finishing again moved when it finished: %v", p.Finished)
	}
	p.Prove("model", true, now)
	p.Go("tools", now)
	p.View("tools", now)
	p.Again(now.Add(3 * time.Hour))
	if !p.Finished.IsZero() || len(p.Gone) != 0 || p.At != "" || p.Started != now.Add(3*time.Hour) || !slices.Equal(p.Proved, []string{"model"}) {
		t.Fatalf("starting over did not clear the run, or lost the tries: %+v", p)
	}
}

func TestNextGoesOnFromTheStepAndAroundFromTheTop(t *testing.T) {
	plan := Make(steps(map[string]string{"language": "done"}), Progress{Way: Full, Gone: []string{"agent"}})
	for _, c := range []struct{ after, want string }{
		{"", "model"}, {"model", "helpers"}, {"helpers", "voice"}, {"keys", "model"}, {"unknown", "model"},
	} {
		if got := plan.Next(c.after); got != c.want {
			t.Errorf("next after %q is %q, want %q", c.after, got, c.want)
		}
	}
	lone := Make(steps(map[string]string{"language": "done", "model": "done", "tools": "lacks"}), Progress{})
	if got := lone.Next("tools"); got != "" {
		t.Errorf("next after the only step that waits is %q, want none", got)
	}
	if !Way("Import") || Way("all") {
		t.Error("the ways are not known by their words")
	}
}
