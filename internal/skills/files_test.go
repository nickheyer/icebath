package skills

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/skills/pending"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func ptr(text string) *string { return &text }

// asks records approval gate calls and returns a preset error.
type asks struct {
	gates  []tools.Gate
	answer error
}

// env returns a tools.Env wired to this mock gate.
func (a *asks) env() *tools.Env {
	return &tools.Env{Platform: "tui", Gate: a.gate}
}

func (a *asks) gate(_ context.Context, g tools.Gate) error {
	a.gates = append(a.gates, g)
	return a.answer
}

// approving creates a test Scope with skills.write_approval enabled and a sample skill named notes.
func approving(t *testing.T) (*Scope, string) {
	t.Helper()
	s := testScope(t)
	if err := s.Config.Set(skillsconfig.WriteApproval, true); err != nil {
		t.Fatal(err)
	}
	return s, testSkill(t, s.Dir(), "notes", "notes")
}

// heldWrites returns all pending skill writes.
func heldWrites(t *testing.T, s *Scope) []Waiting {
	t.Helper()
	held, err := s.Waiting(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// Verify changes inside a skill proceed without prompting when skills.write_approval is off.
func TestSkillFileChangesGoAheadWithApprovalOff(t *testing.T) {
	s := testScope(t)
	dir := testSkill(t, s.Dir(), "notes", "notes")
	a := &asks{}
	skillMD := filepath.Join(dir, "SKILL.md")
	change := []FileChange{{Path: skillMD, Before: textOf(skillMD), After: ptr("---\nname: notes\ndescription: x\n---\nNew.\n")}}
	for _, ctx := range []context.Context{context.Background(), Review(context.Background())} {
		got, err := s.ApproveFiles(ctx, a.env(), change)
		if err != nil || got != (FilesGated{}) {
			t.Fatalf("with approval off got %+v, %v", got, err)
		}
	}
	if len(a.gates) != 0 || len(heldWrites(t, s)) != 0 {
		t.Fatalf("expected 0 gate calls with approval off, got %d", len(a.gates))
	}
}

// Verify foreground agent edits prompt strictly every time while user and non-skill edits bypass approval.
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
			t.Fatalf("allowed change got %+v, %v", got, err)
		}
	}
	if len(a.gates) != 2 {
		t.Fatalf("expected 2 gate calls, got %d", len(a.gates))
	}
	g := a.gates[1]
	if !g.Strict || g.Key != RiskWrite || !strings.Contains(g.Target, "+Body, changed.") {
		t.Fatalf("unexpected gate request: %+v", g)
	}
	if len(g.Edits) != 1 || g.Edits[0].Path != skillMD || *g.Edits[0].Before != before || *g.Edits[0].After != after {
		t.Fatalf("unexpected gate edits: %+v", g.Edits)
	}
	outside := filepath.Join(t.TempDir(), "notes.md")
	if got, err := s.ApproveFiles(ctx, a.env(), []FileChange{{Path: outside, After: ptr("x")}}); err != nil || got != (FilesGated{}) {
		t.Fatalf("change outside skill got %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(As(ctx, ActorUser), a.env(), change); err != nil || got != (FilesGated{}) {
		t.Fatalf("user change got %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(ctx, a.env(), []FileChange{{Path: skillMD, Before: &before, After: &before}}); err != nil ||
		got != (FilesGated{}) {
		t.Fatalf("no-op change got %+v, %v", got, err)
	}
	if len(a.gates) != 2 || len(heldWrites(t, s)) != 0 {
		t.Fatalf("unexpected gate calls for unapproved/no-op edits: %d", len(a.gates))
	}
}

// Verify background reviews stage changes as skill_manage operations without prompting or writing to disk.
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
		t.Fatalf("review change got %+v, %v, gates=%d", got, err, len(a.gates))
	}
	held := heldWrites(t, s)
	if len(held) != 1 {
		t.Fatalf("expected 1 waiting write, got %d", len(held))
	}
	w := held[0]
	if w.Origin != pending.Review || w.Session != "s1" || w.Source != "tui" || w.Reason != "Made by a background review while unattended." ||
		w.Target != "notes" {
		t.Fatalf("unexpected staged record: %+v", w.Record)
	}
	ops := w.Ops
	if len(ops) != 2 || ops[0].Action != "patch" || ops[0].Name != "notes" || deref(ops[0].Content) != after || ops[1].Action != "write_file" ||
		deref(ops[1].FilePath) != "references/extra.md" || deref(ops[1].FileContent) != "# Extra\n" {
		t.Fatalf("unexpected staged ops: %+v", ops)
	}
	if !strings.Contains(got.Message, w.ID) || !strings.Contains(got.Message, "/skills pending") ||
		!strings.Contains(got.Message, "/skills approve "+w.ID) || strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("unexpected message: %q", got.Message)
	}
	if *textOf(skillMD) != before || fsx.Exists(extra) {
		t.Fatal("staged change was written to disk")
	}
	if !strings.Contains(w.Diff, "Operation 1 of 2") || !strings.Contains(w.Diff, "+Reviewed body.") || !strings.Contains(w.Diff, "+# Extra") {
		t.Fatalf("unexpected staged diff: %q", w.Diff)
	}
}

func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// Verify unreplayable skill paths prompt interactively when possible and are refused when unattended.
func TestUnreplayableSkillPathIsRefused(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	change := []FileChange{{Path: filepath.Join(dir, "notes.md"), After: ptr("x")}}
	want := "skills.write_approval is on and nobody could approve this here, and only SKILL.md and files under references, templates, " +
		"scripts and assets can be staged for approval. Nothing was written."
	got, err := s.ApproveFiles(ctx, &tools.Env{Platform: "tui"}, change)
	if err != nil || !got.Refused || got.Held || got.Message != want {
		t.Fatalf("unpromptable unreplayable change got %+v, %v", got, err)
	}
	if got, err := s.ApproveFiles(Review(ctx), &tools.Env{Platform: "tui"}, change); err != nil || got.Message != want {
		t.Fatalf("review unreplayable change got %+v, %v", got, err)
	}
	a := &asks{}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || got != (FilesGated{}) || len(a.gates) != 1 {
		t.Fatalf("approved unreplayable change got %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || got.Message != want {
		t.Fatalf("blocked unreplayable change got %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}
	if got, err := s.ApproveFiles(ctx, a.env(), change); err != nil || !got.Refused ||
		!strings.HasPrefix(got.Message, "skills.write_approval is on and timed out waiting for approval, and only SKILL.md") {
		t.Fatalf("timed-out unreplayable change got %+v, %v", got, err)
	}
	if len(heldWrites(t, s)) != 0 {
		t.Fatal("unreplayable change should not be staged")
	}
}

// Verify blocked prompts stage with the queue directory, timeouts stage without it, and denials refuse.
func TestUnansweredSkillChangeIsHeldWithItsFolder(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	head := filepath.Join(dir, "references", "head.md")
	removal := []FileChange{{Path: head, Before: textOf(head)}}
	a := &asks{answer: &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}}
	got, err := s.ApproveFiles(ctx, a.env(), removal)
	if err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("blocked removal got %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || held[0].Reason != "No user was present to approve it." || held[0].Origin != pending.Foreground ||
		len(held[0].Ops) != 1 || held[0].Ops[0].Action != "remove_file" || deref(held[0].Ops[0].FilePath) != "references/head.md" {
		t.Fatalf("unexpected staged removal: %+v", held)
	}
	if !fsx.Exists(head) || len(a.gates) != 1 || len(a.gates[0].Edits) != 1 || a.gates[0].Edits[0].After != nil {
		t.Fatalf("unexpected removal gate: %+v", a.gates)
	}
	a.answer = &tools.Refusal{Outcome: "timeout", Message: "BLOCKED: timed out."}
	if got, err := s.ApproveFiles(ctx, a.env(), removal); err != nil || !got.Held || strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("timed-out removal got %+v, %v", got, err)
	}
	a.answer = &tools.Refusal{Outcome: "denied", Message: "BLOCKED: Action denied by user."}
	got, err = s.ApproveFiles(ctx, a.env(), removal)
	if err != nil || !got.Refused || !strings.Contains(got.Message, "skill notes was not approved") ||
		!strings.Contains(got.Message, "denied by user") || len(heldWrites(t, s)) != 2 {
		t.Fatalf("denied removal got %+v, %v", got, err)
	}
	// Scheduled jobs include the queue directory regardless of gate outcome.
	a.answer = &tools.Refusal{Outcome: "timeout"}
	job := &tools.Env{Platform: "cron", Gate: a.gate}
	if got, err := s.ApproveFiles(ctx, job, removal); err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("scheduled removal got %+v, %v", got, err)
	}
}

// Verify new skills, deleted directories, and unstageable creations map to the expected operations or rejections.
func TestNewSkillsAndRemovedFoldersAreHeldAsTheirOperations(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	nobody := &tools.Env{Platform: "cron"}
	made := filepath.Join(s.Dir(), "writing", "fresh")
	content := "---\nname: fresh\ndescription: Fresh notes.\n---\nBody.\n"
	got, err := s.ApproveFiles(ctx, nobody, []FileChange{{Path: filepath.Join(made, "references", "a.md"), After: ptr("# A\n")},
		{Path: filepath.Join(made, "SKILL.md"), After: &content}})
	if err != nil || !got.Held || !strings.Contains(got.Message, s.Queue().Dir) {
		t.Fatalf("new skill got %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || len(held[0].Ops) != 2 {
		t.Fatalf("unexpected staged ops: %+v", held)
	}
	create, file := held[0].Ops[0], held[0].Ops[1]
	if category, _ := create.Category.(string); create.Action != "create" || create.Name != "fresh" || category != "writing" ||
		deref(create.Content) != content || file.Action != "write_file" || file.Name != "fresh" || deref(file.FilePath) != "references/a.md" {
		t.Fatalf("unexpected staged new skill ops: %+v", held[0].Ops)
	}
	if fsx.Exists(made) {
		t.Fatal("staged new skill should not exist on disk")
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
			t.Fatalf("%s removal got %+v, %v", label, got, err)
		}
		op := added[0].Ops
		if len(op) != 1 || op[0].Action != c.want.Action || op[0].Name != c.want.Name || deref(op[0].FilePath) != deref(c.want.FilePath) {
			t.Fatalf("%s removal staged as %+v", label, op)
		}
	}
	if !fsx.Exists(filepath.Join(dir, "SKILL.md")) {
		t.Fatal("staged removal should not delete the skill")
	}
	for why, change := range map[string][]FileChange{
		"cannot be combined with other changes": {{Path: dir}, {Path: filepath.Join(made, "SKILL.md"), After: &content}},
		"or one category subdirectory below it": {{Path: filepath.Join(s.Dir(), "a", "b", "c", "SKILL.md"), After: &content}},
		"contains non-text bytes":               {{Path: filepath.Join(dir, "assets", "logo.png"), After: ptr("\xff\xd8\xff")}},
		"cannot create a skill named":           {{Path: filepath.Join(s.Dir(), "Bad Name", "SKILL.md"), After: &content}},
		"already exists":                        {{Path: filepath.Join(s.Dir(), "other", "notes", "SKILL.md"), After: &content}},
	} {
		got, err := s.ApproveFiles(ctx, nobody, change)
		if err != nil || !got.Refused || !strings.Contains(got.Message, why) || !strings.HasSuffix(got.Message, "Nothing was written.") {
			t.Fatalf("refusal for %q got %+v, %v", why, got, err)
		}
	}
}

// Verify shadowed skills cannot be staged because skill_manage cannot target them.
func TestHiddenSkillChangeIsRefused(t *testing.T) {
	s, _ := approving(t)
	external := t.TempDir()
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{external}); err != nil {
		t.Fatal(err)
	}
	hidden := testSkill(t, external, "notes", "notes")
	owned, ok := s.Owner(filepath.Join(hidden, "SKILL.md"))
	if !ok || owned.Dir != fsx.Resolved(hidden) || owned.File != "SKILL.md" {
		t.Fatalf("unexpected owner for hidden skill: %+v, %v", owned, ok)
	}
	got, err := s.ApproveFiles(context.Background(), &tools.Env{}, []FileChange{{Path: filepath.Join(hidden, "SKILL.md"),
		Before: textOf(filepath.Join(hidden, "SKILL.md")), After: ptr("x")}})
	if err != nil || !got.Refused || !strings.Contains(got.Message, "takes precedence in skill_manage") {
		t.Fatalf("hidden skill change got %+v, %v", got, err)
	}
}

// Verify approving a staged change applies it via skill_manage.
func TestApprovingAHeldSkillChangeWritesIt(t *testing.T) {
	s, dir := approving(t)
	ctx := context.Background()
	skillMD := filepath.Join(dir, "SKILL.md")
	after := "---\nname: notes\ndescription: Keeps notes.\n---\nApproved body.\n"
	got, err := s.ApproveFiles(ctx, &tools.Env{}, []FileChange{{Path: skillMD, Before: textOf(skillMD), After: &after}})
	if err != nil || !got.Held {
		t.Fatalf("change got %+v, %v", got, err)
	}
	held := heldWrites(t, s)
	if len(held) != 1 || len(held[0].Ops) != 1 || held[0].Ops[0].Action != "edit" || held[0].Reason != "No approval prompt was available here." {
		t.Fatalf("unexpected staged write: %+v", held)
	}
	said, err := s.Allow(ctx, held[0].ID)
	if err != nil || !strings.HasPrefix(said, "Applied ") {
		t.Fatalf("Allow returned %q, %v", said, err)
	}
	if text := textOf(skillMD); text == nil || *text != after {
		t.Fatalf("SKILL.md after approval = %v", text)
	}
	if len(heldWrites(t, s)) != 0 {
		t.Fatal("approved write still pending")
	}
}

// Verify Owner finds the nearest enclosing skill and ignores support subdirectories, archive paths, and external files.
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
			t.Fatalf("Owner(%s) = %+v, %v, want %+v", path, got, ok, want)
		}
	}
	for _, path := range []string{"", s.Dir(), filepath.Join(s.Dir(), ".usage.json"), filepath.Join(s.Dir(), "ops"),
		filepath.Join(s.Dir(), "ops", "loose.md"), filepath.Join(s.Dir(), ".archive", "old", "SKILL.md"), filepath.Join(t.TempDir(), "x.md")} {
		if got, ok := s.Owner(path); ok {
			t.Fatalf("Owner(%q) = %+v, want false", path, got)
		}
	}
}

// Verify skill_manage approval prompts strictly with file edits, stages when blocked, and stages reviews silently.
func TestSkillManageAsksEveryTimeWithItsFileEdits(t *testing.T) {
	s, dir := approving(t)
	a := &asks{}
	s.Gate, s.Platform = a.gate, "tui"
	ctx := context.Background()
	ops := []Op{{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("Body, patched.")},
		{Action: "write_file", Name: "notes", FilePath: ptr("references/new.md"), FileContent: ptr("# New\n")}}
	for range 2 {
		if got := s.approve(ctx, summarized(ops), ops); got != nil {
			t.Fatalf("allowed write got %v", got)
		}
	}
	if len(a.gates) != 2 || !a.gates[1].Strict || a.gates[1].Key != RiskWrite {
		t.Fatalf("unexpected gates: %+v", a.gates)
	}
	edits := a.gates[0].Edits
	skillMD, added := filepath.Join(dir, "SKILL.md"), filepath.Join(dir, "references", "new.md")
	if len(edits) != 2 || edits[0].Path != skillMD || !strings.Contains(deref(edits[0].After), "Body, patched.") ||
		strings.Contains(deref(edits[0].Before), "patched") || edits[1].Path != added || edits[1].Before != nil || deref(edits[1].After) != "# New\n" {
		t.Fatalf("unexpected edits: %+v", edits)
	}
	a.answer = &tools.Refusal{Outcome: "blocked", Message: "BLOCKED: nobody is there."}
	got := s.approve(ctx, "two changes", ops)
	if staged, _ := got["staged"].(bool); !staged || !strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("blocked write got %v", got)
	}
	s.Gate = nil
	if got := s.approve(ctx, "two changes", ops); !strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("nil-gate write got %v", got)
	}
	s.Gate = a.gate
	asked := len(a.gates)
	got = s.approve(Review(ctx), "two changes", ops)
	if staged, _ := got["staged"].(bool); !staged || len(a.gates) != asked || strings.Contains(got.Text("message"), s.Queue().Dir) {
		t.Fatalf("review write got %v, extra gates=%d", got, len(a.gates)-asked)
	}
	a.answer = &tools.Refusal{Outcome: "denied", Message: "BLOCKED: Action denied by user."}
	if got := s.approve(ctx, "two changes", ops); got.OK() || !strings.Contains(got.Text("error"), "not approved") {
		t.Fatalf("denied write got %v", got)
	}
	if got := s.approve(As(ctx, ActorUser), "two changes", ops); got != nil {
		t.Fatalf("user write got %v", got)
	}
	origins := map[string]int{}
	for _, w := range heldWrites(t, s) {
		origins[w.Origin]++
	}
	if origins[pending.Foreground] != 2 || origins[pending.Review] != 1 {
		t.Fatalf("unexpected staged origins: %v", origins)
	}
	if !fsx.Exists(skillMD) || fsx.Exists(added) {
		t.Fatal("gated write modified disk")
	}
}

// Verify unattended platforms include the queue directory in staged messages, while interactive platforms do not on timeout.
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
				t.Errorf("%s write on %s got %v", who, platform, got)
			}
			files, err := s.ApproveFiles(made, &tools.Env{Platform: platform, Gate: a.gate}, removal)
			if err != nil || !files.Held || strings.Contains(files.Message, s.Queue().Dir) != alone {
				t.Errorf("%s file change on %s got %+v, %v", who, platform, files, err)
			}
		}
	}
}

// Verify approved background deletes archive the skill while foreground deletes remove it.
func TestApprovedBackgroundDeleteIsArchived(t *testing.T) {
	ctx := context.Background()
	for origin, made := range map[string]context.Context{pending.Review: Review(ctx), pending.Curator: As(ctx, ActorCurator), pending.Foreground: ctx} {
		s, dir := approving(t)
		held, err := s.queued(made, []Op{{Action: "delete", Name: "notes"}}, "delete skill 'notes'", "Held for the test.", "tui")
		if err != nil || held.Origin != origin {
			t.Fatalf("%s delete staged as %+v, %v", origin, held, err)
		}
		if said, err := s.Allow(ctx, held.ID); err != nil || !strings.HasPrefix(said, "Applied ") {
			t.Fatalf("Allow(%s) returned %q, %v", origin, said, err)
		}
		archived := fsx.Exists(filepath.Join(s.ArchiveDir(), "notes", "SKILL.md"))
		if fsx.Exists(dir) || archived != (origin != pending.Foreground) {
			t.Fatalf("after %s delete: exists=%v, archived=%v", origin, fsx.Exists(dir), archived)
		}
	}
}

// Verify full-content patches summarize as rewrites while targeted patches report line counts.
func TestWholeTextPatchIsSaidAsARewrite(t *testing.T) {
	content := "---\nname: notes\ndescription: Keeps notes.\n---\nBody.\n"
	for _, action := range []string{"edit", "patch"} {
		if got := gist(Op{Action: action, Name: "notes", Content: &content}); !strings.HasPrefix(got, "rewrite skill 'notes': Keeps notes. (") ||
			!strings.HasSuffix(got, " chars)") {
			t.Errorf("%s summary = %q", action, got)
		}
	}
	if got := gist(Op{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("Body.\nMore.")}); got !=
		"patch skill 'notes' SKILL.md (+2/-1 lines)" {
		t.Errorf("targeted patch summary = %q", got)
	}
	s, _ := approving(t)
	ops := []Op{{Action: "patch", Name: "notes", Content: &content},
		{Action: "write_file", Name: "notes", FilePath: ptr("references/a.md"), FileContent: ptr("# A\n")}}
	if got := s.diffOf(ops); !strings.Contains(got, "Operation 1 of 2: rewrite skill 'notes': Keeps notes. (") {
		t.Errorf("batch diff = %q", got)
	}
	if got := summarized(ops[:1]); !strings.HasPrefix(got, "rewrite skill 'notes'") {
		t.Errorf("single-op summary = %q", got)
	}
}

// Verify staged diff formatting for empty batches, deletions, invalid paths, and sequential patches.
func TestHeldWriteDiffs(t *testing.T) {
	s, _ := approving(t)
	if got := s.diffOf(nil); got != "No operations staged." {
		t.Fatalf("empty diff = %q", got)
	}
	if got := s.diffOf([]Op{{Action: "delete", Name: "notes"}}); got != "Deletes skill notes." {
		t.Fatalf("delete diff = %q", got)
	}
	// Invalid paths are rejected without reading disk.
	for file, want := range map[string]string{"../../secret.md": "Path traversal", "notes.md": "File must be under one of"} {
		got := s.diffOf([]Op{{Action: "patch", Name: "notes", FilePath: ptr(file), OldString: ptr("a"), NewString: ptr("b")}})
		if !strings.HasPrefix(got, "The operation would not apply: "+want) {
			t.Fatalf("diff for %s = %q", file, got)
		}
	}
	// Sequential patches fold prior edits forward while failed patches leave content unchanged.
	got := s.diffOf([]Op{{Action: "patch", Name: "notes", OldString: ptr("Body."), NewString: ptr("First.")},
		{Action: "patch", Name: "notes", OldString: ptr("First."), NewString: ptr("Second.")},
		{Action: "patch", Name: "notes", OldString: ptr("Missing."), NewString: ptr("Third.")},
		{Action: "patch", Name: "notes", OldString: ptr("Second."), NewString: ptr("Fourth.")}})
	parts := strings.Split(got, "\n\nOperation ")
	if len(parts) != 4 || !strings.Contains(parts[1], "2 of 4") || !strings.Contains(parts[1], "-First.") ||
		!strings.Contains(parts[1], "+Second.") || !strings.Contains(parts[2], "The patch would not apply now") ||
		!strings.Contains(parts[3], "-Second.") || !strings.Contains(parts[3], "+Fourth.") {
		t.Fatalf("chained patch diff = %q", got)
	}
	// Operations on a skill created earlier in the same batch diff against its created content.
	made := "---\nname: fresh\ndescription: Fresh.\n---\nStart.\n"
	got = s.diffOf([]Op{{Action: "create", Name: "fresh", Content: &made},
		{Action: "patch", Name: "fresh", OldString: ptr("Start."), NewString: ptr("Then.")}})
	if !strings.Contains(got, "-Start.") || !strings.Contains(got, "+Then.") {
		t.Fatalf("create+patch diff = %q", got)
	}
}

// Verify skills.write_approval parses booleans and affirmative strings for both registered and unregistered configs.
func TestApprovalReadsTheSettingAsWritten(t *testing.T) {
	s := testScope(t)
	for value, want := range map[any]bool{true: true, false: false, "on": true, " Enabled ": true, "yes": true, "off": false} {
		if err := s.Config.Set(skillsconfig.WriteApproval, value); err != nil {
			t.Fatal(err)
		}
		if got := skillsconfig.Approval(s.Config); got != want {
			t.Fatalf("Approval(%#v) = %v, want %v", value, got, want)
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
			t.Fatalf("unregistered Approval(%q) = %v, want %v", value, got, want)
		}
	}
	if skillsconfig.Approval(nil) {
		t.Fatal("Approval(nil) = true, want false")
	}
}

// Verify review, attended, and actor context provenance helpers.
func TestReviewProvenance(t *testing.T) {
	ctx := context.Background()
	if Reviewing(ctx) || Unattended(ctx) || Origin(ctx) != pending.Foreground {
		t.Fatal("background context unexpectedly marked as review")
	}
	if curator := As(ctx, ActorCurator); Reviewing(curator) || Origin(curator) != pending.Curator {
		t.Fatal("curator context mismatch")
	}
	review := Review(ctx)
	if !Reviewing(review) || !Unattended(review) || Origin(review) != pending.Review || Origin(As(review, ActorAgent)) != pending.Review {
		t.Fatal("unattended review context mismatch")
	}
	attended := Attended(review)
	if !Reviewing(attended) || Unattended(attended) || Origin(attended) != pending.Review || actor(attended) != ActorCurator {
		t.Fatal("attended review context mismatch")
	}
	if Unattended(Review(Attended(ctx))) || !Unattended(review) || Reviewing(Attended(ctx)) || Unattended(Attended(ctx)) {
		t.Fatal("review/attended context flags leaked or depended on wrapping order")
	}
}
