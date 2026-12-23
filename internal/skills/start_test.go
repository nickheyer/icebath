package skills

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Verify a skill write reports its start only once it is cleared: a write whose approval is denied, and one that is staged, never start,
// while an approved write and an approved batch each start once, before their files change.
func TestSkillWriteStartsOnlyOnceCleared(t *testing.T) {
	s, dir := approving(t)
	skillMD := filepath.Join(dir, "SKILL.md")
	original := fileText(t, skillMD)
	var seen []string
	s.Start = func(context.Context) { seen = append(seen, fileText(t, skillMD)) }
	a := &asks{answer: &tools.Refusal{Outcome: "denied", Message: "BLOCKED: Action denied by user."}}
	s.Gate, s.Platform = a.gate, "tui"
	ctx := context.Background()
	op := Op{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("Body, patched.")}
	if got, err := s.Manage(ctx, op); err != nil || got.OK() {
		t.Fatalf("a denied write = %v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}
	if got, err := s.Batch(ctx, []Op{op}); err != nil || got["staged"] != true {
		t.Fatalf("a write whose approval timed out = %v, %v, want it staged", got, err)
	}
	if len(seen) != 0 || fileText(t, skillMD) != original {
		t.Fatalf("a denied or staged write started %d times and left %q", len(seen), fileText(t, skillMD))
	}
	a.answer = nil
	if got, err := s.Manage(ctx, op); err != nil || !got.OK() {
		t.Fatalf("an approved write = %v, %v", got, err)
	}
	if len(seen) != 1 || seen[0] != original || !strings.Contains(fileText(t, skillMD), "Body, patched.") {
		t.Fatalf("an approved write started %d times, seeing %q at its start", len(seen), seen)
	}
	seen = nil
	ops := []Op{{Action: "write_file", Name: "notes", FilePath: ptr("references/a.md"), FileContent: ptr("a\n")},
		{Action: "write_file", Name: "notes", FilePath: ptr("references/b.md"), FileContent: ptr("b\n")}}
	if got, err := s.Batch(ctx, ops); err != nil || !got.OK() {
		t.Fatalf("an approved batch = %v, %v", got, err)
	}
	if len(seen) != 1 {
		t.Errorf("an approved batch of two writes started %d times, want once", len(seen))
	}
	if _, err := os.Stat(filepath.Join(dir, "references", "b.md")); err != nil {
		t.Errorf("the approved batch did not write its files: %v", err)
	}
}

// Verify a skill load that asks for a missing secret starts only once the secret is given, right before it is saved: a declined question
// starts nothing and saves nothing, and an answered one starts once and saves the answer.
func TestSkillLoadStartsOnlyOnceASecretIsGiven(t *testing.T) {
	s := testScope(t)
	putText(t, filepath.Join(s.Dir(), "keyed", "SKILL.md"),
		"---\nname: keyed\ndescription: Needs a key.\nrequired_environment_variables:\n  - SKILL_START_TEST_KEY\n---\nBody.\n")
	t.Setenv("SKILL_START_TEST_KEY", "")
	s.Peek = true
	starts := 0
	s.Start = func(context.Context) { starts++ }
	answer, refusal := "", errors.New("declined")
	s.Ask = func(context.Context, string, Variable) (string, error) { return answer, refusal }
	ctx := context.Background()
	s.View(ctx, "keyed", "", false)
	if starts != 0 || envValue(s.Config, "SKILL_START_TEST_KEY") != "" {
		t.Fatalf("a load whose secret was declined started %d times and saved %q", starts, envValue(s.Config, "SKILL_START_TEST_KEY"))
	}
	answer, refusal = "value-a", nil
	s.View(ctx, "keyed", "", false)
	if starts != 1 || envValue(s.Config, "SKILL_START_TEST_KEY") != "value-a" {
		t.Fatalf("a load whose secret was given started %d times and saved %q", starts, envValue(s.Config, "SKILL_START_TEST_KEY"))
	}
}
