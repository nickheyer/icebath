package app

import (
	"slices"
	"testing"
	"unicode/utf8"

	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func TestFindingTagBoundedAndConcise(t *testing.T) {
	t.Run("extracts short text prefix", func(t *testing.T) {
		f := &doctorv1.Finding{
			Text: "Message a bot: requires a connected chat app",
			Ref:  "tools.ready/chat_send",
		}
		if got := findingTag(f); got != "Message a bot" {
			t.Fatalf("got %q, want %q", got, "Message a bot")
		}
	})

	t.Run("summarizes comma-separated refs within cap", func(t *testing.T) {
		f := &doctorv1.Finding{
			Text: "RetainDB needs an API key.",
			Ref: "tools.ready/RetainDB profile,RetainDB search,RetainDB context,RetainDB remember," +
				"RetainDB forget,RetainDB upload,RetainDB files,RetainDB read file",
		}
		got := findingTag(f)
		if utf8.RuneCountInString(got) > maxFindingTagRunes {
			t.Fatalf("tag %q exceeds %d runes", got, maxFindingTagRunes)
		}
		if got != "RetainDB profile +7" {
			t.Fatalf("got %q, want %q", got, "RetainDB profile +7")
		}
	})

	t.Run("truncates single long ref within cap", func(t *testing.T) {
		f := &doctorv1.Finding{
			Text: "Something is missing.",
			Ref:  "area.check/very_long_single_finding_identifier_name",
		}
		got := findingTag(f)
		if utf8.RuneCountInString(got) > maxFindingTagRunes {
			t.Fatalf("tag %q exceeds %d runes", got, maxFindingTagRunes)
		}
	})
}

func TestRemakeHidesInfoAndGoodByDefault(t *testing.T) {
	check := &doctorv1.Check{Name: "tools.ready", Title: "Tools"}
	p := &page{
		plan: []*doctorv1.Check{check},
		results: map[string]*doctorv1.Result{
			"tools.ready": {
				Check: check,
				Findings: []*doctorv1.Finding{
					{Status: doctorv1.Status_STATUS_GOOD, Ref: "a/good"},
					{Status: doctorv1.Status_STATUS_NOTE, Ref: "a/info"},
					{Status: doctorv1.Status_STATUS_WARN, Ref: "a/warn"},
					{Status: doctorv1.Status_STATUS_FAIL, Ref: "a/fail"},
				},
			},
		},
	}

	p.remake()
	if len(p.rows) != 2 {
		t.Fatalf("default remake rows = %d, want 2 (warn + fail only)", len(p.rows))
	}
	for _, r := range p.rows {
		st := r.finding.GetStatus()
		if st != doctorv1.Status_STATUS_WARN && st != doctorv1.Status_STATUS_FAIL {
			t.Fatalf("unexpected default status in rows: %v", st)
		}
	}

	p.fine = true
	p.remake()
	if len(p.rows) != 4 {
		t.Fatalf("fine=true remake rows = %d, want 4", len(p.rows))
	}
}

func TestRemakePreservesSelectionAcrossRerun(t *testing.T) {
	env := &cards.Env{Theme: theme.Blackwall(), Keys: keys.Default()}
	p := &page{kit: &tui.Kit{Env: env}, keepAt: -1}
	p.list = cards.NewList(env, cards.ListSpec{
		Title:   "Doctor",
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    p.cells,
	})

	c1 := &doctorv1.Check{Name: "install.command", Title: "icebath command"}
	c2 := &doctorv1.Check{Name: "models.dev", Title: "Model details"}
	c3 := &doctorv1.Check{Name: "tools.browser", Title: "Browser"}
	p.plan = []*doctorv1.Check{c1, c2, c3}
	p.results = map[string]*doctorv1.Result{
		c1.Name: {Check: c1, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "missing", Ref: "install.command/command"}}},
		c2.Name: {Check: c2, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "unreachable", Ref: "models.dev/unreachable"}}},
		c3.Name: {Check: c3, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "no chromium", Ref: "tools.browser/chromium"}}},
	}
	p.remake()
	if !p.list.Select(1) {
		t.Fatal("failed to select row 1")
	}

	// Simulate p.start() remembering the selection before clearing plan/results.
	p.keepRef, p.keepCheck, p.keepAt = p.rows[1].finding.GetRef(), p.rows[1].check.GetName(), -1
	p.plan, p.results, p.running = nil, map[string]*doctorv1.Result{}, true
	p.remake()
	if p.list.Index() != -1 {
		t.Fatalf("empty list index = %d, want -1", p.list.Index())
	}

	// Plan arrives, then checks stream in and finish.
	p.plan = []*doctorv1.Check{c1, c2, c3}
	p.remake()
	if p.list.Index() != 1 {
		t.Fatalf("plan index = %d, want 1", p.list.Index())
	}
	p.results[c1.Name] = &doctorv1.Result{Check: c1, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "missing", Ref: "install.command/command"}}}
	p.results[c2.Name] = &doctorv1.Result{Check: c2, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "unreachable", Ref: "models.dev/unreachable", Dismissed: true}}}
	p.results[c3.Name] = &doctorv1.Result{Check: c3, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "no chromium", Ref: "tools.browser/chromium"}}}
	p.running = false
	p.remake()
	if p.list.Index() != 1 {
		t.Fatalf("after rerun index = %d, want 1 (stayed on dismissed finding)", p.list.Index())
	}
}

func TestAskedParsesFixAndTargetInEitherOrder(t *testing.T) {
	tests := []struct {
		words   string
		repair  bool
		finding string
		only    []string
		live    bool
		offline bool
	}{
		{"fix", true, "", nil, false, false},
		{"fix models.dev", true, "", []string{"models.dev"}, false, false},
		{"models.dev fix", true, "", []string{"models.dev"}, false, false},
		{"fix models.dev/unreachable", true, "models.dev/unreachable", nil, false, false},
		{"models.dev/unreachable fix", true, "models.dev/unreachable", nil, false, false},
		{"install.command/command --repair", true, "install.command/command", nil, false, false},
		{"models.dev/unreachable", false, "", []string{"models.dev"}, false, false},
		{"--live offline", false, "", nil, true, true},
	}
	for _, tc := range tests {
		got := asked("work", tc.words)
		if got.GetProfile() != "work" || got.GetRepair() != tc.repair || got.GetFinding() != tc.finding ||
			!slices.Equal(got.GetOnly(), tc.only) || got.GetLive() != tc.live || got.GetOffline() != tc.offline {
			t.Errorf("asked(%q) = {Repair:%v Finding:%q Only:%v Live:%v Offline:%v}, want {Repair:%v Finding:%q Only:%v Live:%v Offline:%v}",
				tc.words, got.GetRepair(), got.GetFinding(), got.GetOnly(), got.GetLive(), got.GetOffline(),
				tc.repair, tc.finding, tc.only, tc.live, tc.offline)
		}
	}
}

func TestCellsRebuildOnThemeChange(t *testing.T) {
	env := &cards.Env{Theme: theme.Blackwall(), Keys: keys.Default()}
	check := &doctorv1.Check{Name: "models.dev", Title: "Model details"}
	p := &page{
		kit:     &tui.Kit{Env: env},
		plan:    []*doctorv1.Check{check},
		results: map[string]*doctorv1.Result{check.Name: {Check: check, Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_WARN, Text: "unreachable", Ref: "models.dev/unreachable"}}}},
	}
	p.remake()
	first := p.cells()[0][0]
	env.Theme = theme.Plain()
	second := p.cells()[0][0]
	if first == second {
		t.Fatalf("cells did not rebuild when theme changed: both rendered mark %q", first)
	}
}
