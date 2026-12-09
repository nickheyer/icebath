package tools

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The scope of a skill call carries the call's surface, session and approval gate, which the strict gate of a skill write asks through,
// and no gate where the call has none
func TestScopeCarriesTheCallGate(t *testing.T) {
	r := &registrant{skills: &skills.Registry{}, views: map[string]*served{}}
	var asked []tools.Gate
	env := &tools.Env{Platform: "tui", Gate: func(_ context.Context, g tools.Gate) error {
		asked = append(asked, g)
		return nil
	}}
	s := r.scope(&tools.Call{SessionID: "s1", Env: env})
	if s.Platform != "tui" || s.Session != "s1" || s.Gate == nil {
		t.Fatalf("the scope of a call is on %q for %q, with a gate %v", s.Platform, s.Session, s.Gate != nil)
	}
	if err := s.Gate(context.Background(), tools.Gate{Key: skills.RiskWrite, Strict: true}); err != nil || len(asked) != 1 || !asked[0].Strict ||
		asked[0].Key != skills.RiskWrite {
		t.Fatalf("the scope's gate asked %+v, %v", asked, err)
	}
	if bare := r.scope(&tools.Call{Env: &tools.Env{}}); bare.Gate != nil {
		t.Fatal("a call with no gate gives its scope one")
	}
}

// A read of a transcript that asks for previews cuts what skill_view returns as long text, as upstream lists it among its tools with long
// results, and treats the list and the changes of skills as every tool that declares nothing, which upstream names in neither list
func TestSkillReadsAreCutAsLongText(t *testing.T) {
	want := map[string]tools.Preview{skills.ListTool: {}, skills.ViewTool: {Long: true}, skills.ManageTool: {}}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("the skill tools are %d, want %d", len(defs), len(want))
	}
	for _, def := range defs {
		expected, ok := want[def.Name]
		if !ok {
			t.Errorf("the skill tools have %s, which is not one of %v", def.Name, skills.Tools)
			continue
		}
		if got := def.Preview; got.Whole != expected.Whole || got.Long != expected.Long || len(got.Bodies) > 0 || len(got.Scalars) > 0 {
			t.Errorf("%s declares the preview %+v, want %+v", def.Name, got, expected)
		}
	}
}
