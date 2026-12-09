package skills

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

func ptr(text string) *string { return &text }

// What a session's approval gate was asked, and what it answers every time
type asks struct {
	gates  []tools.Gate
	answer error
}

// Environment of a call in a window of the app, whose gate is this one
func (a *asks) env() *tools.Env {
	return &tools.Env{Platform: "tui", Gate: a.gate}
}

func (a *asks) gate(_ context.Context, g tools.Gate) error {
	a.gates = append(a.gates, g)
	return a.answer
}

// Scope over a fresh profile with skills.write_approval on, and the folder of its one skill, notes
func approving(t *testing.T) (*Scope, string) {
	t.Helper()
	s := testScope(t)
	if err := s.Config.Set(skillsconfig.WriteApproval, true); err != nil {
		t.Fatal(err)
	}
	return s, testSkill(t, s.Dir(), "notes", "notes")
}

// The writes of skills waiting for approval
func heldWrites(t *testing.T, s *Scope) []Waiting {
	t.Helper()
	held, err := s.Waiting(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// With skills.write_approval off, a change inside a skill goes ahead unasked, from the agent and from a review alike
func TestSkillFileChangesGoAheadWithApprovalOff(t *testing.T) {
	s := testScope(t)
	dir := testSkill(t, s.Dir(), "notes", "notes")
	a := &asks{}
	skillMD := filepath.Join(dir, "SKILL.md")
	change := []FileChange{{Path: skillMD, Before: textOf(skillMD), After: ptr("---\nname: notes\ndescription: x\n---\nNew.\n")}}
	for _, ctx := range []context.Context{context.Background(), Review(context.Background())} {
		got, err := s.ApproveFiles(ctx, a.env(), change)
		if err != nil || got != (FilesGated{}) {
			t.Fatalf("with approval off the change came to %+v, %v", got, err)
		}
	}
	if len(a.gates) != 0 || len(heldWrites(t, s)) != 0 {
		t.Fatalf("with approval off the user was asked %d times", len(a.gates))
	}
}

// The agent's change inside a skill asks the user every time, strictly, showing the change; an answer never lets the next one through.
// Changes outside every skill, and the user's own, are never asked about
func TestForegroundSkillChangeAsksEveryTime(t *testing.T) {
	s, dir := approving(t)
	a := &asks{}
	ctx := context.Background()
	skillMD := filepath.Join(dir, "SKILL.md")
	before := *textOf(skillMD)
	after := strings.Replace(before, "Body.", "Body, changed.", 1)
	change := []FileChange{{Path: skillMD, Before: &before, After: &after}}
	for range 2 {
		if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || got != (FilesGated{}) {
			t.Fatalf("an allowed change came to %+v, %v", got, err)
		}
	}
	if len(a.gates) != 2 {
		t.Fatalf("two changes asked %d times", len(a.gates))
	}
	g := a.gates[1]
	if !g.Strict || g.Key != RiskWrite || !strings.Contains(g.Target, "+Body, changed.") {
		t.Fatalf("the change was asked as %+v", g)
	}
	if len(g.Edits) != 1 || g.Edits[0].Path != skillMD || *g.Edits[0].Before != before || *g.Edits[0].After != after {
		t.Fatalf("the change was shown as %+v", g.Edits)
	}
	outside := filepath.Join(t.TempDir(), "notes.md")
	if got, err := s.ApproveFiles(ctx, a.env(), []FileChange{{Path: outside, After: ptr("x")}}); err != nil || got != (FilesGated{}) {
		t.Fatalf("a change outside every skill came to %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(As(ctx, ActorUser), a.env(), change); err != nil || got != (FilesGated{}) {
		t.Fatalf("the user's own change came to %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(ctx, a.env(), []FileChange{{Path: skillMD, Before: &before, After: &before}}); err != nil ||
		got != (FilesGated{}) {
		t.Fatalf("a change that changes nothing came to %+v, %v", got, err)
	}
	if len(a.gates) != 2 || len(heldWrites(t, s)) != 0 {
		t.Fatalf("changes nobody needs to approve asked %d times", len(a.gates))
	}
}

// A review never asks: its changes are held as the skill_manage operations that make them, a SKILL.md and a new file in one write, and
// nothing is written
func TestReviewHoldsSkillChanges(t *testing.T) {
	s, dir := approving(t)
	s.Session = "s1"
	a := &asks{}
	skillMD := filepath.Join(dir, "SKILL.md")
	before := *textOf(skillMD)
	after := "---\nname: notes\ndescription: Keeps notes.\n---\nReviewed body.\n"
	extra := filepath.Join(dir, "references", "extra.md")
	got, err := s.ApproveFiles(Review(context.Background()), a.env(), []FileChange{{Path: skillMD, Before: &before, After: &after},
		{Path: extra, After: ptr("# Extra\n")}})
	if err != nil || !got.Held || got.Refused || len(a.gates) != 0 {
		t.Fatalf("a review's change came to %+v, %v, asking %d times", got, err, len(a.gates))
	}
	held := heldWrites(t, s)
	if len(held) != 1 {
		t.Fatalf("%d writes wait", len(held))
	}
	w := held[0]
	if w.Origin != pending.Review || w.Session != "s1" || w.Source != "tui" || w.Reason != "A background review made it while nobody watched." ||
		w.Target != "notes" {
		t.Fatalf("the held write is %+v", w.Record)
	}
	ops := w.Ops
	if len(ops) != 2 || ops[0].Action != "patch" || ops[0].Name != "notes" || deref(ops[0].Content) != after || ops[1].Action != "write_file" ||
		deref(ops[1].FilePath) != "references/extra.md" || deref(ops[1].FileContent) != "# Extra\n" {
		t.Fatalf("the held operations are %+v", ops)
	}
	if !strings.Contains(got.Message, w.ID) || !strings.Contains(got.Message, "/skills pending") ||
		!strings.Contains(got.Message, "Waiting page in /skills") || strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("the reply is %q", got.Message)
	}
	if *textOf(skillMD) != before || fsx.Exists(extra) {
		t.Fatal("a held change was written")
	}
	if !strings.Contains(w.Diff, "Operation 1 of 2") || !strings.Contains(w.Diff, "+Reviewed body.") || !strings.Contains(w.Diff, "+# Extra") {
		t.Fatalf("the held write shows %q", w.Diff)
	}
}

// Text of a pointer, empty for none
func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// A change to a file of a skill skill_manage can't write is asked about where someone can answer, and refused where nobody does
func TestUnreplayableSkillPathIsRefused(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	change := []FileChange{{Path: filepath.Join(dir, "notes.md"), After: ptr("x")}}
	want := "skills.write_approval is on and nobody could approve this here, and only SKILL.md and files under references, templates, " +
		"scripts and assets can be held for approval. Nothing was written."
	got, err := s.ApproveFiles(ctx, &tools.Env{Platform: "tui"}, change)
	if err != nil || !got.Refused || got.Held || got.Message != want {
		t.Fatalf("an unreplayable change nobody can be asked about came to %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(Review(ctx), &tools.Env{Platform: "tui"}, change); err != nil || got.Message != want {
		t.Fatalf("a review's unreplayable change came to %+v, %v", got, err)
	}
	a := &asks{}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || got != (FilesGated{}) || len(a.gates) != 1 {
		t.Fatalf("an allowed unreplayable change came to %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || got.Message != want {
		t.Fatalf("an unreplayable change nobody was there for came to %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || !got.Refused ||
		!strings.HasPrefix(got.Message, "skills.write_approval is on and nobody answered in time, and only SKILL.md") {
		t.Fatalf("an unreplayable change nobody answered came to %+v, %v", got, err)
	}
	if len(heldWrites(t, s)) != 0 {
		t.Fatal("an unreplayable change was held")
	}
}

// Where nobody was there the change is held and the reply names the folder it waits in; a timeout holds it without; a denial refuses it
func TestUnansweredSkillChangeIsHeldWithItsFolder(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	head := filepath.Join(dir, "references", "head.md")
	removal := []FileChange{{Path: head, Before: textOf(head)}}
	a := &asks{answer: &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}}
	got, err := s.ApproveFiles(ctx, a.env(), removal)
	if err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("a removal nobody was there for came to %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || held[0].Reason != "Nobody was there to approve it." || held[0].Origin != pending.Foreground ||
		len(held[0].Ops) != 1 || held[0].Ops[0].Action != "remove_file" || deref(held[0].Ops[0].FilePath) != "references/head.md" {
		t.Fatalf("the held write is %+v", held)
	}
	if !fsx.Exists(head) || len(a.gates) != 1 || len(a.gates[0].Edits) != 1 || a.gates[0].Edits[0].After != nil {
		t.Fatalf("the removal was asked as %+v", a.gates)
	}
	a.answer = &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}
	if got, err := s.ApproveFiles(ctx, a.env(), removal); err != nil || !got.Held || strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("a removal nobody answered came to %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "denied", Message: "BLOCKED: Action denied by user."}
	got, err = s.ApproveFiles(ctx, a.env(), removal)
	if err != nil || !got.Refused || !strings.Contains(got.Message, "the skill notes was not approved") ||
		!strings.Contains(got.Message, "denied by user") || len(heldWrites(t, s)) != 2 {
		t.Fatalf("a denied removal came to %+v, %v", got, err)
	}
	// A scheduled job names the folder whatever answers
	a.answer = &tools.Refusal{Outcome: "timeout"}
	job := &tools.Env{Platform: "cron", Gate: a.gate}
	if got, err := s.ApproveFiles(ctx, job, removal); err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("a scheduled job's removal came to %+v, %v", got, err)
	}
}

// A new skill is held as its create, files beside it after it; a skill's folder that goes is held as a delete, a folder in it file by file.
// What skill_manage can't make as one write, nothing but text, and a new skill where skill_manage makes none are refused
func TestNewSkillsAndRemovedFoldersAreHeldAsTheirOperations(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	nobody := &tools.Env{Platform: "cron"}
	made := filepath.Join(s.Dir(), "writing", "fresh")
	content := "---\nname: fresh\ndescription: Fresh notes.\n---\nBody.\n"
	got, err := s.ApproveFiles(ctx, nobody, []FileChange{{Path: filepath.Join(made, "references", "a.md"), After: ptr("# A\n")},
		{Path: filepath.Join(made, "SKILL.md"), After: &content}})
	if err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("a new skill came to %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || len(held[0].Ops) != 2 {
		t.Fatalf("the held writes are %+v", held)
	}
	create, file := held[0].Ops[0], held[0].Ops[1]
	if category, _ := create.Category.(string); create.Action != "create" || create.Name != "fresh" || category != "writing" ||
		deref(create.Content) != content || file.Action != "write_file" || file.Name != "fresh" || deref(file.FilePath) != "references/a.md" {
		t.Fatalf("a new skill is held as %+v", held[0].Ops)
	}
	if fsx.Exists(made) {
		t.Fatal("a held new skill was made")
	}
	for label, c := range map[string]struct {
		change FileChange
		want   Op
	}{
		"skill":  {FileChange{Path: dir}, Op{Action: "delete", Name: "notes"}},
		"folder": {FileChange{Path: filepath.Join(dir, "references")}, Op{Action: "remove_file", Name: "notes", FilePath: ptr("references/head.md")}},
		"rule":   {FileChange{Path: filepath.Join(dir, "SKILL.md")}, Op{Action: "remove_file", Name: "notes", FilePath: ptr("SKILL.md")}},
	} {
		known := map[string]bool{}
		for _, w := range heldWrites(t, s) {
			known[w.ID] = true
		}
		got, err := s.ApproveFiles(ctx, nobody, []FileChange{c.change})
		var added []Waiting
		for _, w := range heldWrites(t, s) {
			if !known[w.ID] {
				added = append(added, w)
			}
		}
		if err != nil || !got.Held || len(added) != 1 || !strings.Contains(got.Message, added[0].ID) {
			t.Fatalf("the %s removal came to %+v, %v", label, got, err)
		}
		op := added[0].Ops
		if len(op) != 1 || op[0].Action != c.want.Action || op[0].Name != c.want.Name || deref(op[0].FilePath) != deref(c.want.FilePath) {
			t.Fatalf("the %s removal is held as %+v", label, op)
		}
	}
	if !fsx.Exists(filepath.Join(dir, "SKILL.md")) {
		t.Fatal("a held removal removed the skill")
	}
	for why, change := range map[string][]FileChange{
		"removed together with other changes":  {{Path: dir}, {Path: filepath.Join(made, "SKILL.md"), After: &content}},
		"only where skill_manage makes skills": {{Path: filepath.Join(s.Dir(), "a", "b", "c", "SKILL.md"), After: &content}},
		"bytes that are not text":              {{Path: filepath.Join(dir, "assets", "logo.png"), After: ptr("\xff\xd8\xff")}},
		"takes no skill named":                 {{Path: filepath.Join(s.Dir(), "Bad Name", "SKILL.md"), After: &content}},
		"already exists":                       {{Path: filepath.Join(s.Dir(), "other", "notes", "SKILL.md"), After: &content}},
	} {
		got, err := s.ApproveFiles(ctx, nobody, change)
		if err != nil || !got.Refused || !strings.Contains(got.Message, why) || !strings.HasSuffix(got.Message, "Nothing was written.") {
			t.Fatalf("a change refused for %q came to %+v, %v", why, got, err)
		}
	}
}

// A skill another of its name comes before can't be reached by skill_manage, so its change can't be held
func TestHiddenSkillChangeIsRefused(t *testing.T) {
	s, _ := approving(t)
	external := t.TempDir()
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{external}); err != nil {
		t.Fatal(err)
	}
	hidden := testSkill(t, external, "notes", "notes")
	owned, ok := s.Owner(filepath.Join(hidden, "SKILL.md"))
	if !ok || owned.Dir != fsx.Resolved(hidden) || owned.File != "SKILL.md" {
		t.Fatalf("the hidden skill's file is owned as %+v, %v", owned, ok)
	}
	got, err := s.ApproveFiles(context.Background(), &tools.Env{}, []FileChange{{Path: filepath.Join(hidden, "SKILL.md"),
		Before: textOf(filepath.Join(hidden, "SKILL.md")), After: ptr("x")}})
	if err != nil || !got.Refused || !strings.Contains(got.Message, "comes first for skill_manage") {
		t.Fatalf("a change of a hidden skill came to %+v, %v", got, err)
	}
}

// Approving a held change applies it through skill_manage, as the agent made it
func TestApprovingAHeldSkillChangeWritesIt(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	skillMD := filepath.Join(dir, "SKILL.md")
	after := "---\nname: notes\ndescription: Keeps notes.\n---\nApproved body.\n"
	got, err := s.ApproveFiles(ctx, &tools.Env{}, []FileChange{{Path: skillMD, Before: textOf(skillMD), After: &after}})
	if err != nil || !got.Held {
		t.Fatalf("the change came to %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || len(held[0].Ops) != 1 || held[0].Ops[0].Action != "edit" || held[0].Reason != "Nobody could be asked where it was made." {
		t.Fatalf("the held write is %+v", held)
	}
	said, err := s.Allow(ctx, held[0].ID)
	if err != nil || !strings.HasPrefix(said, "Applied ") {
		t.Fatalf("approving the held change said %q, %v", said, err)
	}
	if text := textOf(skillMD); text == nil || *text != after {
		t.Fatalf("after approval SKILL.md holds %v", text)
	}
	if len(heldWrites(t, s)) != 0 {
		t.Fatal("the approved write still waits")
	}
}

// Where it is found among the profile's skills: the nearest skill above a path, a support folder never a skill, a SKILL.md about to be made
// counted, and the skill folders themselves, the archive and paths outside none
func TestOwnerFindsTheSkillOfAPath(t *testing.T) {
	s := testScope(t)
	dir := testSkill(t, s.Dir(), "ops/notes", "team-notes")
	root := fsx.Resolved(dir)
	for path, want := range map[string]Owned{
		filepath.Join(dir, "SKILL.md"):                    {"notes", root, "SKILL.md"},
		filepath.Join(dir, "references", "head.md"):       {"notes", root, "references/head.md"},
		filepath.Join(dir, "references", "deep", "x.md"):  {"notes", root, "references/deep/x.md"},
		filepath.Join(dir, "references", "SKILL.md"):      {"notes", root, "references/SKILL.md"},
		filepath.Join(dir, ".git", "config"):              {"notes", root, ".git/config"},
		dir:                                               {"notes", root, ""},
		filepath.Join(s.Dir(), "ops", "made", "SKILL.md"): {"made", filepath.Join(fsx.Resolved(filepath.Join(s.Dir(), "ops")), "made"), "SKILL.md"},
	} {
		if got, ok := s.Owner(path); !ok || got != want {
			t.Fatalf("%s is owned as %+v, %v, want %+v", path, got, ok, want)
		}
	}
	for _, path := range []string{"", s.Dir(), filepath.Join(s.Dir(), ".usage.json"), filepath.Join(s.Dir(), "ops"),
		filepath.Join(s.Dir(), "ops", "loose.md"), filepath.Join(s.Dir(), ".archive", "old", "SKILL.md"), filepath.Join(t.TempDir(), "x.md")} {
		if got, ok := s.Owner(path); ok {
			t.Fatalf("%q is owned as %+v", path, got)
		}
	}
}

// The skill tool's own gate asks every time, strictly, with each file the write changes; nobody there holds the write naming its folder, and
// a review holds it unasked
func TestSkillManageAsksEveryTimeWithItsFileEdits(t *testing.T) {
	s, dir := approving(t)
	a := &asks{}
	s.Gate, s.Platform = a.gate, "tui"
	ctx := context.Background()
	ops := []Op{{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("Body, patched.")},
		{Action: "write_file", Name: "notes", FilePath: ptr("references/new.md"), FileContent: ptr("# New\n")}}
	for range 2 {
		if got := s.approve(ctx, summarized(ops), ops); got != nil {
			t.Fatalf("an allowed write came to %v", got)
		}
	}
	if len(a.gates) != 2 || !a.gates[1].Strict || a.gates[1].Key != RiskWrite {
		t.Fatalf("the write was asked as %+v", a.gates)
	}
	edits := a.gates[0].Edits
	skillMD, added := filepath.Join(dir, "SKILL.md"), filepath.Join(dir, "references", "new.md")
	if len(edits) != 2 || edits[0].Path != skillMD || !strings.Contains(deref(edits[0].After), "Body, patched.") ||
		strings.Contains(deref(edits[0].Before), "patched") || edits[1].Path != added || edits[1].Before != nil || deref(edits[1].After) != "# New\n" {
		t.Fatalf("the write was shown as %+v", edits)
	}
	a.answer = &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}
	got := s.approve(ctx, "two changes", ops)
	if staged, _ := got["staged"].(bool); !staged || !strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("a write nobody was there for came to %v", got)
	}
	s.Gate = nil
	if got := s.approve(ctx, "two changes", ops); !strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("a write nobody could be asked about came to %v", got)
	}
	s.Gate = a.gate
	asked := len(a.gates)
	got = s.approve(Review(ctx), "two changes", ops)
	if staged, _ := got["staged"].(bool); !staged || len(a.gates) != asked || strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("a review's write came to %v, asking %d times", got, len(a.gates)-asked)
	}
	a.answer = &tools.Refusal{Outcome: "denied", Message: "BLOCKED: Action denied by user."}
	if got := s.approve(ctx, "two changes", ops); got.OK() || !strings.Contains(got.Text("error"), "not approved") {
		t.Fatalf("a denied write came to %v", got)
	}
	if got := s.approve(As(ctx, ActorUser), "two changes", ops); got != nil {
		t.Fatalf("the user's own write came to %v", got)
	}
	origins := map[string]int{}
	for _, w := range heldWrites(t, s) {
		origins[w.Origin]++
	}
	if origins[pending.Foreground] != 2 || origins[pending.Review] != 1 {
		t.Fatalf("the held writes come from %v", origins)
	}
	if !fsx.Exists(skillMD) || fsx.Exists(added) {
		t.Fatal("a write that was asked about was made")
	}
}

// On a surface nobody answers on, a chat's webhook, a Microsoft Graph webhook, the API server or a kanban worker, a held write names the
// folder it waits in whoever made it, as a scheduled job's does; on a window or a chat someone answers in, a write nobody answered in
// time does not
func TestHeldWriteOnAnUnattendedSurfaceNamesItsFolder(t *testing.T) {
	s, dir := approving(t)
	a := &asks{answer: &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}}
	s.Gate = a.gate
	ctx := context.Background()
	ops := []Op{{Action: "write_file", Name: "notes", FilePath: ptr("references/new.md"), FileContent: ptr("# New\n")}}
	head := filepath.Join(dir, "references", "head.md")
	removal := []FileChange{{Path: head, Before: textOf(head)}}
	for platform, alone := range map[string]bool{"webhook": true, "msgraph_webhook": true, "api_server": true, "kanban": true, "cron": true,
		"tui": false, "telegram": false} {
		s.Platform = platform
		for who, made := range map[string]context.Context{"agent": ctx, "review": Review(ctx), "curator": As(ctx, ActorCurator)} {
			got := s.approve(made, "a new file", ops)
			if staged, _ := got["staged"].(bool); !staged || strings.Contains(got.Text("message"), s.Queue().Dir) != alone {
				t.Errorf("the %s's write on %s came to %v", who, platform, got)
			}
			files, err := s.ApproveFiles(made, &tools.Env{Platform: platform, Gate: a.gate}, removal)
			if err != nil || !files.Held || strings.Contains(files.Message, s.Queue().Dir) != alone {
				t.Errorf("the %s's change on %s came to %+v, %v", who, platform, files, err)
			}
		}
	}
}

// A delete a review or the curator made and the user approved later archives the skill, as the review's own delete does, so it stays
// recoverable; the agent's own approved delete removes it
func TestApprovedBackgroundDeleteIsArchived(t *testing.T) {
	ctx := context.Background()
	for origin, made := range map[string]context.Context{pending.Review: Review(ctx), pending.Curator: As(ctx, ActorCurator), pending.Foreground: ctx} {
		s, dir := approving(t)
		held, err := s.queued(made, []Op{{Action: "delete", Name: "notes"}}, "delete skill 'notes'", "Held for the test.", "tui")
		if err != nil || held.Origin != origin {
			t.Fatalf("the %s delete was held as %+v, %v", origin, held, err)
		}
		if said, err := s.Allow(ctx, held.ID); err != nil || !strings.HasPrefix(said, "Applied ") {
			t.Fatalf("approving the %s delete said %q, %v", origin, said, err)
		}
		archived := fsx.Exists(filepath.Join(s.ArchiveDir(), "notes", "SKILL.md"))
		if fsx.Exists(dir) || archived != (origin != pending.Foreground) {
			t.Fatalf("after the approved %s delete the skill is there %v and archived %v", origin, fsx.Exists(dir), archived)
		}
	}
}

// A patch that carries a whole SKILL.md is said as the rewrite it is, with the description it sets, as an edit is, alone and as an
// operation of a batch; a targeted patch counts its lines
func TestWholeTextPatchIsSaidAsARewrite(t *testing.T) {
	content := "---\nname: notes\ndescription: Keeps notes.\n---\nBody.\n"
	for _, action := range []string{"edit", "patch"} {
		if got := gist(Op{Action: action, Name: "notes", Content: &content}); !strings.HasPrefix(got, "rewrite skill 'notes': Keeps notes. (") ||
			!strings.HasSuffix(got, " chars)") {
			t.Errorf("a %s carrying the whole text is said as %q", action, got)
		}
	}
	if got := gist(Op{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("Body.\nMore.")}); got !=
		"patch skill 'notes' SKILL.md (+2/-1 lines)" {
		t.Errorf("a targeted patch is said as %q", got)
	}
	s, _ := approving(t)
	ops := []Op{{Action: "patch", Name: "notes", Content: &content},
		{Action: "write_file", Name: "notes", FilePath: ptr("references/a.md"), FileContent: ptr("# A\n")}}
	if got := s.diffOf(ops); !strings.Contains(got, "Operation 1 of 2: rewrite skill 'notes': Keeps notes. (") {
		t.Errorf("a batch rewriting SKILL.md shows %q", got)
	}
	if got := summarized(ops[:1]); !strings.HasPrefix(got, "rewrite skill 'notes'") {
		t.Errorf("a write of one whole text patch is summed up as %q", got)
	}
}

// What a held write shows: an empty batch in words, a deletion in words
func TestHeldWriteDiffs(t *testing.T) {
	s, _ := approving(t)
	if got := s.diffOf(nil); got != "The write holds no operations." {
		t.Fatalf("an empty write shows %q", got)
	}
	if got := s.diffOf([]Op{{Action: "delete", Name: "notes"}}); got != "Deletes the skill notes." {
		t.Fatalf("a deletion shows %q", got)
	}
	// A file skill_manage would refuse is never read, only said to be refused
	for file, want := range map[string]string{"../../secret.md": "Path traversal", "notes.md": "File must be under one of"} {
		got := s.diffOf([]Op{{Action: "patch", Name: "notes", FilePath: ptr(file), OldString: ptr("a"), NewString: ptr("b")}})
		if !strings.HasPrefix(got, "The operation would not apply: "+want) {
			t.Fatalf("a patch of %s shows %q", file, got)
		}
	}
	// Each patch folds over what the ones before it left, and one that would not apply leaves the file as it was for the next
	got := s.diffOf([]Op{{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("First.")},
		{Action: "patch", Name: "notes", OldString: ptr("First."), NewString: ptr("Second.")},
		{Action: "patch", Name: "notes", OldString: ptr("Missing."), NewString: ptr("Third.")},
		{Action: "patch", Name: "notes", OldString: ptr("Second."), NewString: ptr("Fourth.")}})
	parts := strings.Split(got, "\n\nOperation ")
	if len(parts) != 4 || !strings.Contains(parts[1], "2 of 4") || !strings.Contains(parts[1], "-First.") ||
		!strings.Contains(parts[1], "+Second.") || !strings.Contains(parts[2], "The patch would not apply now") ||
		!strings.Contains(parts[3], "-Second.") || !strings.Contains(parts[3], "+Fourth.") {
		t.Fatalf("a chain of patches shows %q", got)
	}
	// The ops of a write a skill made in the same write diff against what its create wrote
	made := "---\nname: fresh\ndescription: Fresh.\n---\nStart.\n"
	got = s.diffOf([]Op{{Action: "create", Name: "fresh", Content: &made},
		{Action: "patch", Name: "fresh", OldString: ptr("Start."), NewString: ptr("Then.")}})
	if !strings.Contains(got, "-Start.") || !strings.Contains(got, "+Then.") {
		t.Fatalf("a patch of a skill made in the same write shows %q", got)
	}
}

// The setting reads as on from a bool or from the text people write for yes, as the settings keep it and as written where no section reads it
func TestApprovalReadsTheSettingAsWritten(t *testing.T) {
	s := testScope(t)
	for value, want := range map[any]bool{true: true, false: false, "on": true, " Enabled ": true, "yes": true, "off": false} {
		if err := s.Config.Set(skillsconfig.WriteApproval, value); err != nil {
			t.Fatal(err)
		}
		if got := skillsconfig.Approval(s.Config); got != want {
			t.Fatalf("skills.write_approval of %#v reads as %v", value, got)
		}
	}
	bare := config.New(t.TempDir())
	if err := bare.Load(); err != nil {
		t.Fatal(err)
	}
	if err := bare.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bare.Close() })
	for value, want := range map[string]bool{" YES ": true, "1": true, "True": true, "on": true, "enabled": true, "nope": false, "": false} {
		if err := bare.Set(skillsconfig.WriteApproval, value); err != nil {
			t.Fatal(err)
		}
		if got := skillsconfig.Approval(bare); got != want {
			t.Fatalf("an unread skills.write_approval of %q reads as %v", value, got)
		}
	}
	if skillsconfig.Approval(nil) {
		t.Fatal("no settings read as approval on")
	}
}

// Who a review is, asked for or not, and who a held write says asked for it
func TestReviewProvenance(t *testing.T) {
	ctx := context.Background()
	if Reviewing(ctx) || Unattended(ctx) || Origin(ctx) != pending.Foreground {
		t.Fatal("a plain context reads as a review")
	}
	if curator := As(ctx, ActorCurator); Reviewing(curator) || Origin(curator) != pending.Curator {
		t.Fatal("the curator reads as a review, or not as the curator")
	}
	review := Review(ctx)
	if !Reviewing(review) || !Unattended(review) || Origin(review) != pending.Review || Origin(As(review, ActorAgent)) != pending.Review {
		t.Fatal("a review nobody asked for reads otherwise")
	}
	attended := Attended(review)
	if !Reviewing(attended) || Unattended(attended) || Origin(attended) != pending.Review || actor(attended) != ActorCurator {
		t.Fatal("a review the user asked for reads otherwise")
	}
	if Unattended(Review(Attended(ctx))) || !Unattended(review) || Reviewing(Attended(ctx)) || Unattended(Attended(ctx)) {
		t.Fatal("asking for a review leaks into another context, or depends on the order it is marked in")
	}
}
