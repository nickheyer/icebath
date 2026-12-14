package firstrun

import (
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
		{ID: "keys", Title: "Terminal keys", Order: 100, Here: true},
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
			found: map[string]string{"commands": "done", "keys": "absent"},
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
			shown:    "language=done model=done helpers=due agent=due voice=due commands=due tools=due chats=due import=due blank=due keys=due",
			current:  "voice", due: true},
		{name: "completed viewed step advances to next due step",
			found:    map[string]string{"language": "done", "model": "done"},
			progress: Progress{Way: Full, At: "model", Started: now, Gone: []string{"helpers"}},
			shown:    "language=done model=done helpers=gone agent=due voice=due commands=due tools=due chats=due import=due blank=due keys=due",
			current:  "agent", due: true},
		{name: "finished run never reopens automatically even if model is unconfigured",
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
			found:    map[string]string{"language": "done", "model": "done", "keys": "absent", "voice": "absent"},
			progress: Progress{Way: Full, Started: now, Proved: []string{"model"}, Gone: []string{"helpers", "agent", "commands", "tools", "chats", "import", "blank"}},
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
	p.Prove("model", true, now)
	p.Prove("model", true, now)
	if len(p.Skipped) != 0 || !slices.Equal(p.Proved, []string{"model"}) {
		t.Fatalf("Unskip or duplicate Prove failed: %+v", p)
	}
	p.Prove("model", false, now)
	if len(p.Proved) != 0 {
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
	p.Prove("model", true, now)
	p.Go("tools", now)
	p.View("tools", now)
	p.Again(now.Add(3 * time.Hour))
	if !p.Finished.IsZero() || len(p.Gone) != 0 || p.At != "" || p.Started != now.Add(3*time.Hour) || !slices.Equal(p.Proved, []string{"model"}) {
		t.Fatalf("Again did not reset state while preserving Proved: %+v", p)
	}
}

func TestNextGoesOnFromTheStepAndAroundFromTheTop(t *testing.T) {
	plan := Make(steps(map[string]string{"language": "done"}), Progress{Way: Full, Gone: []string{"agent"}})
	for _, c := range []struct{ after, want string }{
		{"", "model"}, {"model", "helpers"}, {"helpers", "voice"}, {"keys", "model"}, {"unknown", "model"},
	} {
		if got := plan.Next(c.after); got != c.want {
			t.Errorf("Next(%q) = %q, want %q", c.after, got, c.want)
		}
	}
	lone := Make(steps(map[string]string{"language": "done", "model": "done", "tools": "lacks"}), Progress{Proved: []string{"model"}})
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
