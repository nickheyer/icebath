package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
)

// declaredKinds returns the values of the Event constants the kanban config package declares, read from its source.
func declaredKinds(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "config", "events.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if !strings.HasPrefix(name.Name, "Event") {
					continue
				}
				literal, ok := value.Values[i].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					t.Fatalf("%s is not a string constant", name.Name)
				}
				kind, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				kinds = append(kinds, kind)
			}
		}
	}
	return kinds
}

// TestEveryEventKindIsListedOnceAndUnknownKindsAreRefused verifies that EventKinds lists every declared event kind exactly once with a
// title and a meaning, that the EventKinds call lists them in that order, and that an unknown kind is refused by Events, WatchEvents and
// /kanban events --kinds while a known kind filters.
func TestEveryEventKindIsListedOnceAndUnknownKindsAreRefused(t *testing.T) {
	declared := declaredKinds(t)
	if len(declared) != len(kanbanconfig.EventKinds) {
		t.Errorf("%d event kinds are declared and %d listed", len(declared), len(kanbanconfig.EventKinds))
	}
	for _, kind := range declared {
		listed := 0
		for _, each := range kanbanconfig.EventKinds {
			if each == kind {
				listed++
			}
		}
		if listed != 1 {
			t.Errorf("event kind %s is listed %d times, want once", kind, listed)
		}
		if about := kanbanconfig.EventAbout[kind]; about[0] == "" || about[1] == "" {
			t.Errorf("event kind %s has no title or meaning: %q", kind, about)
		}
	}
	if len(kanbanconfig.EventAbout) != len(kanbanconfig.EventKinds) {
		t.Errorf("%d event kinds have a title and %d are listed", len(kanbanconfig.EventAbout), len(kanbanconfig.EventKinds))
	}
	s := served(t)
	ctx := t.Context()
	listed, err := s.EventKinds(ctx, &kanbanv1.EventKindsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, kind := range listed.GetKinds() {
		kinds = append(kinds, kind.GetKind())
		if about := kanbanconfig.EventAbout[kind.GetKind()]; kind.GetTitle() != about[0] || kind.GetAbout() != about[1] {
			t.Errorf("EventKinds says %q for %s, want %q", kind.GetTitle(), kind.GetKind(), about[0])
		}
	}
	if !slices.Equal(kinds, kanbanconfig.EventKinds) {
		t.Errorf("EventKinds = %v, want %v", kinds, kanbanconfig.EventKinds)
	}
	made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Watched"), Assignee: "default"})
	created, err := s.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", Kinds: []string{kanbanconfig.EventCreated}})
	if err != nil {
		t.Fatal(err)
	}
	if events := created.GetEvents(); len(events) != 1 || events[0].GetKind() != kanbanconfig.EventCreated {
		t.Errorf("events of the created kind = %v", events)
	}
	_, err = s.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", Kinds: []string{kanbanconfig.EventCreated, "made_up"}})
	coded(t, err, connect.CodeInvalidArgument, "Events with an unknown kind")
	if failure, ok := err.(*connect.Error); !ok || !strings.Contains(failure.Message(), "Unknown event kind made_up.") {
		t.Errorf("the refusal of an unknown kind = %v", err)
	}
	err = s.WatchEvents(ctx, &kanbanv1.WatchEventsRequest{Profile: "default", Kinds: []string{"made_up"}},
		kanbanv1connect.KanbanServiceWatchEventsServerStream{})
	coded(t, err, connect.CodeInvalidArgument, "WatchEvents with an unknown kind")
	if _, err := s.verbs.Run(ctx, From{Profile: "default"}, "", "events --kinds created,made_up"); err == nil ||
		!strings.Contains(err.Error(), "Unknown event kind made_up.") {
		t.Errorf("/kanban events --kinds with an unknown kind = %v", err)
	}
	if _, err := board.KindsOf([]string{" Created ", kanbanconfig.EventCreated, ""}); err != nil {
		t.Errorf("KindsOf refuses a known kind in another case: %v", err)
	}
}

// Verify board settings formatting preserves raw env-var references like ${NAME} rather than expanded values.
func TestTheBoardSettingsAreSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	kanbanconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_WORKER", "unexpanded-worker")
	t.Setenv("ICEBATH_TEST_EVERY", "90s")
	for key, value := range map[string]any{kanbanconfig.Profiles: []any{"${ICEBATH_TEST_WORKER}"},
		kanbanconfig.Interval: "${ICEBATH_TEST_EVERY}", kanbanconfig.DefaultAssignee: "${ICEBATH_TEST_WORKER}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	v := &Verbs{config: cfg}
	if got := v.allowed(); got != "${ICEBATH_TEST_WORKER}" {
		t.Errorf("allowed() = %q, want ${ICEBATH_TEST_WORKER}", got)
	}
	if got := v.said(kanbanconfig.Interval); got != "${ICEBATH_TEST_EVERY}" {
		t.Errorf("said(Interval) = %q, want ${ICEBATH_TEST_EVERY}", got)
	}
	// Verify runtime GetString still resolves the env var.
	if got := cfg.GetString(kanbanconfig.DefaultAssignee); got != "unexpanded-worker" {
		t.Errorf("GetString(DefaultAssignee) = %q, want unexpanded-worker", got)
	}
	if err := cfg.Set(kanbanconfig.Interval, "2m"); err != nil {
		t.Fatal(err)
	}
	if got := v.said(kanbanconfig.Interval); got == "" || got == "${ICEBATH_TEST_EVERY}" {
		t.Errorf("said(Interval) after literal update = %q", got)
	}
}

// Verify that statusMark and severityMark give the glyph for every board status and severity and "?" otherwise, and that braced cuts
// the same span from a model answer as the pattern (?s)\{.*\} finds.
func TestMarksAndBracedAnswers(t *testing.T) {
	for status, want := range map[string]string{board.Triage: "◇", board.Todo: "◻", board.Scheduled: "⏱", board.Ready: "▶", board.Running: "●",
		board.Blocked: "⊘", board.Review: "◎", board.Done: "✓", board.Archived: "—", "lost": "?", "": "?"} {
		if got := statusMark(status); got != want {
			t.Errorf("statusMark(%q) = %q, want %q", status, got, want)
		}
	}
	for severity, want := range map[string]string{board.Warning: "⚠", board.Error: "!!", board.Critical: "!!!", "info": "?"} {
		if got := severityMark(severity); got != want {
			t.Errorf("severityMark(%q) = %q, want %q", severity, got, want)
		}
	}
	blob := regexp.MustCompile(`(?s)\{.*\}`)
	for _, text := range []string{"", "{", "}", "}{", "x}{y", "{}", "Here:\n```json\n{\"est_tokens\": 5}\n```", "{a} and {b}", "{a\n}\n}",
		"no braces", "} {\xff}", "{ only open"} {
		if got, want := braced(text), blob.FindString(text); got != want {
			t.Errorf("braced(%q) = %q, want %q", text, got, want)
		}
	}
}
