package tools

import (
	"context"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestScopeCarriesTheCallGate verifies scope copies platform, session, and gate from the tool call.
func TestScopeCarriesTheCallGate(t *testing.T) {
	r := &registrant{skills: &skills.Registry{}, views: map[string]*served{}}
	var asked []tools.Gate
	env := &tools.Env{Platform: "tui", Gate: func(_ context.Context, g tools.Gate) error {
		asked = append(asked, g)
		return nil
	}}
	s := r.scope(&tools.Call{SessionID: "s1", Env: env})
	if s.Platform != "tui" || s.Session != "s1" || s.Gate == nil {
		t.Fatalf("scope platform=%q session=%q hasGate=%v", s.Platform, s.Session, s.Gate != nil)
	}
	if err := s.Gate(context.Background(), tools.Gate{Key: skills.RiskWrite, Strict: true}); err != nil || len(asked) != 1 || !asked[0].Strict ||
		asked[0].Key != skills.RiskWrite {
		t.Fatalf("scope gate calls=%+v err=%v", asked, err)
	}
	if bare := r.scope(&tools.Call{Env: &tools.Env{}}); bare.Gate != nil {
		t.Fatal("scope unexpectedly set a gate when call had no gate")
	}
}

// TestSkillReadsAreCutAsLongText verifies skill_view configures Long preview truncation
// while skills_list and skill_manage keep default preview settings.
func TestSkillReadsAreCutAsLongText(t *testing.T) {
	want := map[string]tools.Preview{skills.ListTool: {}, skills.ViewTool: {Long: true}, skills.ManageTool: {}}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("tool count = %d, want %d", len(defs), len(want))
	}
	for _, def := range defs {
		expected, ok := want[def.Name]
		if !ok {
			t.Errorf("unexpected skill tool %s (expected one of %v)", def.Name, skills.Tools)
			continue
		}
		if got := def.Preview; got.Whole != expected.Whole || got.Long != expected.Long || len(got.Bodies) > 0 || len(got.Scalars) > 0 {
			t.Errorf("%s preview = %+v, want %+v", def.Name, got, expected)
		}
	}
}
