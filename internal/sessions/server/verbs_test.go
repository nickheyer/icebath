package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// pruning is an in-memory store that previews and deletes its rows by title, and runs a maintenance task that says one line or reports
// the store held by another process.
type pruning struct {
	sessions.Store
	rows  []*sessionsv1.Session
	asked []*sessionsv1.PruneRequest
	held  bool
}

func (p *pruning) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": p} }

func (p *pruning) CountPrune(context.Context, *sessionsv1.Filter) (*sessionsv1.PruneCounts, error) {
	return &sessionsv1.PruneCounts{Matches: int64(len(p.rows))}, nil
}

func (p *pruning) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	p.asked = append(p.asked, proto.CloneOf(request))
	out := &sessionsv1.PruneResponse{}
	for _, row := range p.rows {
		named := len(request.GetFilter().GetIds()) == 0 || slices.Contains(request.GetFilter().GetIds(), row.GetId())
		if named && strings.Contains(strings.ToLower(row.GetTitle()), strings.ToLower(request.GetFilter().GetTitle())) {
			out.Sessions = append(out.Sessions, proto.CloneOf(row))
		}
	}
	if !request.GetDryRun() {
		out.Deleted = int32(len(out.GetSessions()))
	}
	return out, nil
}

func (p *pruning) Maintain(_ context.Context, request *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	if p.held && !request.GetForce() {
		return &sessions.HeldError{Text: "Another icebath process has the session store open."}
	}
	progress("Merged the search index.", sessions.ToneGood)
	return nil
}

// storageAsker returns the asker of a /storage command typed in a desktop client of srv's default profile.
func storageAsker(t *testing.T, srv *service) Asker {
	return Asker{Config: srv.config, Folder: t.TempDir(), Platform: "desktop"}
}

// TestStorageDeletePreviewsThenDeletesWhatItPreviewed verifies that /storage delete only previews until apply, and that apply deletes
// exactly the sessions the preview listed.
func TestStorageDeletePreviewsThenDeletesWhatItPreviewed(t *testing.T) {
	store := &pruning{rows: []*sessionsv1.Session{{Id: "s-plan", Profile: "default", Title: "Plan", Source: "desktop", Messages: 3},
		{Id: "s-notes", Profile: "default", Title: "Notes", Source: "telegram", Messages: 1}}}
	srv := servedBy(t, store)
	verbs, asker := verbsOf(srv), storageAsker(t, srv)
	said, err := verbs.Storage(t.Context(), asker, "delete --title plan")
	if err != nil || !strings.Contains(said, "s-plan") || strings.Contains(said, "s-notes") || !strings.Contains(said, "Nothing was deleted") {
		t.Fatalf("/storage delete preview = (%q, %v)", said, err)
	}
	if len(store.asked) != 1 || !store.asked[0].GetDryRun() {
		t.Fatalf("preview asked %v, want one dry run", store.asked)
	}
	said, err = verbs.Storage(t.Context(), asker, "delete --title plan apply")
	if err != nil || !strings.Contains(said, "Deleted 1 session.") {
		t.Fatalf("/storage delete apply = (%q, %v)", said, err)
	}
	last := store.asked[len(store.asked)-1]
	if last.GetDryRun() || !slices.Equal(last.GetFilter().GetIds(), []string{"s-plan"}) {
		t.Errorf("apply deleted with %v, want the previewed s-plan alone", last)
	}
}

// TestStorageAnswersItsRulesAndUsage verifies the archive narrowing rule, the help, an unknown command and a chat app naming a file.
func TestStorageAnswersItsRulesAndUsage(t *testing.T) {
	srv := servedBy(t, &pruning{})
	verbs, asker := verbsOf(srv), storageAsker(t, srv)
	if _, err := verbs.Storage(t.Context(), asker, "archive --idle 14"); err == nil || !strings.Contains(err.Error(), "besides idle") {
		t.Errorf("/storage archive with idle alone = %v, want the narrowing rule", err)
	}
	if said, err := verbs.Storage(t.Context(), asker, "help"); err != nil || !strings.Contains(said, "`rescue <file> [<output>]`") {
		t.Errorf("/storage help = (%q, %v)", said, err)
	}
	if said, err := verbs.Storage(t.Context(), asker, "help journal"); err != nil || said != "/storage journal wal|delete [<file>] [force]" {
		t.Errorf("/storage help journal = (%q, %v)", said, err)
	}
	if said, err := verbs.Storage(t.Context(), asker, "shred"); err != nil || !strings.Contains(said, "has no command shred") {
		t.Errorf("/storage shred = (%q, %v), want a usage answer", said, err)
	}
	chat := Asker{Config: srv.config, Platform: "telegram"}
	if _, err := verbs.Storage(t.Context(), chat, "restore backup.jsonl"); err == nil || !strings.Contains(err.Error(), "not in a chat app") {
		t.Errorf("/storage restore from a chat app = %v, want a refusal", err)
	}
}

// TestStorageTaskSaysItsLinesAndHowToForce verifies that a maintenance verb answers with the lines the task said, and that a task another
// process blocked says how to run it anyway.
func TestStorageTaskSaysItsLinesAndHowToForce(t *testing.T) {
	store := &pruning{}
	srv := servedBy(t, store)
	verbs, asker := verbsOf(srv), storageAsker(t, srv)
	if said, err := verbs.Storage(t.Context(), asker, "optimize"); err != nil || said != "Merged the search index." {
		t.Errorf("/storage optimize = (%q, %v)", said, err)
	}
	store.held = true
	if _, err := verbs.Storage(t.Context(), asker, "optimize"); err == nil || !strings.Contains(err.Error(), "with force") {
		t.Errorf("/storage optimize on a held store = %v, want how to force it", err)
	}
	if said, err := verbs.Storage(t.Context(), asker, "optimize force"); err != nil || said != "Merged the search index." {
		t.Errorf("/storage optimize force = (%q, %v)", said, err)
	}
}

// TestSaveRefusesOptionsThatDoNotFit verifies the rules Save holds before anything runs.
func TestSaveRefusesOptionsThatDoNotFit(t *testing.T) {
	for _, check := range []struct {
		request *sessionsv1.SaveRequest
		says    string
	}{
		{&sessionsv1.SaveRequest{Format: "pdf"}, "is not known"},
		{&sessionsv1.SaveRequest{Format: "md", Upload: true}, "trace and trajectory"},
		{&sessionsv1.SaveRequest{Format: "html", Prompts: true}, "md and jsonl"},
		{&sessionsv1.SaveRequest{Format: "md", DeleteAfter: true}, "name one session"},
		{&sessionsv1.SaveRequest{Format: "jsonl", Session: "s1", DeleteAfter: true}, "name one session"},
		{&sessionsv1.SaveRequest{Format: "trace", Upload: true, KeepToken: true}, "token to keep"},
	} {
		if said := saveRefusal(check.request); !strings.Contains(said, check.says) || !strings.HasSuffix(said, ".") {
			t.Errorf("saveRefusal(%v) = %q, want a sentence saying %q", check.request, said, check.says)
		}
	}
	for _, fine := range []*sessionsv1.SaveRequest{{}, {Format: "qmd", Session: "s1", DeleteAfter: true}, {Format: "jsonl", Prompts: true},
		{Format: "trajectory", Upload: true, Token: "t", KeepToken: true}} {
		if said := saveRefusal(fine); said != "" {
			t.Errorf("saveRefusal(%v) = %q, want it accepted", fine, said)
		}
	}
}
