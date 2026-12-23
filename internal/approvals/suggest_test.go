package approvals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shellTool is the synthetic command-running tool name for tests.
const shellTool = "run_shell"

// registryTools simulates a non-command tool, a command-running tool, and a code-running tool.
var registryTools = []tools.Def{{Name: "read_page"}, {Name: shellTool, Runs: tools.RunsCommands, Subject: "command"},
	{Name: "run_script", Runs: tools.RunsCode, Subject: "code"}}

// callRow represents a stored assistant message containing serialized tool calls.
type callRow struct {
	session, calls string
	at             time.Time
}

// resultRow represents a stored tool result entry.
type resultRow struct {
	session, call, tool, text string
	at                        time.Time
}

// trafficStore is an in-memory sessions.Store fake that records Suggest query parameters; unexpected methods panic on the embedded nil Store.
type trafficStore struct {
	sessions.Store
	listed  []*sessionsv1.Session
	calls   []callRow
	results []resultRow
	// failing is returned by CallsNaming when non-nil.
	failing error

	filter *sessionsv1.Filter
	// Recorded query arguments for CallsNaming, ResultsHolding, and timestamps.
	named []string
	held  [][]string
	since []time.Time
}

func (f *trafficStore) Bare(_ context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	f.filter = filter
	var out []*sessionsv1.Session
	for _, session := range f.listed {
		if session.GetProfile() == filter.GetProfile() {
			out = append(out, session)
		}
	}
	return out, false, nil
}

func (f *trafficStore) CallsNaming(_ context.Context, since time.Time, word string, each func(session, calls string) error) error {
	f.named, f.since = append(f.named, word), append(f.since, since)
	if f.failing != nil {
		return f.failing
	}
	for _, row := range f.calls {
		if row.at.Before(since) || !strings.Contains(strings.ToLower(row.calls), strings.ToLower(word)) {
			continue
		}
		if err := each(row.session, row.calls); err != nil {
			return err
		}
	}
	return nil
}

func (f *trafficStore) ResultsHolding(_ context.Context, since time.Time, words []string, each func(session, call, tool, text string) error) error {
	f.held, f.since = append(f.held, words), append(f.since, since)
	for _, row := range f.results {
		holds := slices.ContainsFunc(words, func(word string) bool { return strings.Contains(strings.ToLower(row.text), strings.ToLower(word)) })
		if row.at.Before(since) || !holds {
			continue
		}
		if err := each(row.session, row.call, row.tool, row.text); err != nil {
			return err
		}
	}
	return nil
}

// toolCall constructs a storedCall with argument set to text.
func toolCall(t *testing.T, id, tool, argument, text string) storedCall {
	t.Helper()
	arguments, err := json.Marshal(map[string]string{argument: text})
	if err != nil {
		t.Fatal(err)
	}
	var call storedCall
	call.ID, call.Function.Name, call.Function.Arguments = id, tool, string(arguments)
	return call
}

// shellCall constructs a storedCall for shellTool running command.
func shellCall(t *testing.T, id, command string) storedCall {
	t.Helper()
	return toolCall(t, id, shellTool, "command", command)
}

// replyText serializes tool calls as stored on an assistant message.
func replyText(t *testing.T, calls ...storedCall) string {
	t.Helper()
	text, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// Sample tool result JSON strings with and without user approval notes.
const (
	approvedNote = `{"output": "done", "exit_code": 0, "approval": "Command required approval (flagged) and was approved by the user."}`
	ranNote      = `{"output": "done", "exit_code": 0}`
)

// Verify Suggest mines user-approved commands within the window in a bounded pass, deduplicating compacted copies and composite IDs while filtering other profiles and old entries.
func TestSuggestReadsTheWindowAndTheHistoryOnceEach(t *testing.T) {
	a, cfg, _ := approving(t, "")
	now := time.Now()
	store := &trafficStore{
		listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}, {Id: "s2", Profile: "default"}, {Id: "s9", Profile: "other"}},
		calls: []callRow{
			{"s1", replyText(t, shellCall(t, "c1", "docker restart web")), now.Add(-2 * time.Hour)},
			// Duplicate compacted copy of the same reply.
			{"s1", replyText(t, shellCall(t, "c1", "docker restart web")), now.Add(-time.Hour)},
			{"s2", replyText(t, toolCall(t, "c2", "read_page", "url", "docker restart page"), shellCall(t, "c3|fc_3", "docker restart db")),
				now.Add(-2 * time.Hour)},
			{"s2", replyText(t, shellCall(t, "c4", "docker stop api")), now.Add(-time.Hour)},
			{"s2", replyText(t, shellCall(t, "c7", "docker kill cache")), now.Add(-time.Hour)},
			{"s2", replyText(t, shellCall(t, "c8", "ls -la")), now.Add(-time.Hour)},
			{"s9", replyText(t, shellCall(t, "c5", "docker restart web")), now.Add(-time.Hour)},
			{"s1", replyText(t, shellCall(t, "c6", "docker restart old")), now.Add(-100 * 24 * time.Hour)},
		},
		results: []resultRow{
			{"s1", "c1", shellTool, approvedNote, now.Add(-time.Hour)},
			{"s2", "c3", shellTool, approvedNote, now.Add(-time.Hour)},
			{"s2", "c4", shellTool, "BLOCKED: User denied this command. The user has NOT consented to this action.", now.Add(-time.Hour)},
			{"s2", "c7", shellTool, approvedNote, now.Add(-time.Hour)},
			{"s2", "c8", shellTool, approvedNote, now.Add(-time.Hour)},
			{"s9", "c5", shellTool, approvedNote, now.Add(-time.Hour)},
			{"s1", "c6", shellTool, approvedNote, now.Add(-100 * 24 * time.Hour)},
		},
	}
	lifecycle := a.reader(cfg).Dangerous("docker restart web")
	if proposable[lifecycle] == nil || a.reader(cfg).Dangerous("docker kill cache") != lifecycle {
		t.Fatalf("unexpected risk classes: docker restart=%q, docker kill=%q", lifecycle, a.reader(cfg).Dangerous("docker kill cache"))
	}
	before := time.Now()
	proposals, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	want := []Proposal{
		{Pattern: "docker restart *", Kind: "glob", Count: 2, Classes: []string{lifecycle},
			Examples: []string{"docker restart web", "docker restart db"}},
		{Pattern: "docker kill *", Kind: "glob", Count: 1, Classes: []string{lifecycle}, Examples: []string{"docker kill cache"}},
	}
	if !reflect.DeepEqual(proposals, want) {
		t.Fatalf("Suggest returned\n%+v\nwant\n%+v", proposals, want)
	}
	if !slices.Equal(store.named, []string{shellTool, shellTool}) || len(store.held) != 1 || !slices.Equal(store.held[0], []string{approvalKey}) {
		t.Fatalf("unexpected store queries: named=%v, held=%v", store.named, store.held)
	}
	// Windowed calls/results queries start 90 days back; full call-ID uniqueness scan starts at zero time.
	if len(store.since) != 3 || !store.since[2].IsZero() {
		t.Fatalf("unexpected since timestamps: %v", store.since)
	}
	for _, since := range store.since[:2] {
		if since.Before(before.Add(-90*24*time.Hour)) || since.After(after.Add(-90*24*time.Hour)) {
			t.Fatalf("expected 90-day cutoff, got since=%v", since)
		}
	}
	if store.filter.GetProfile() != "default" || store.filter.GetActiveAfter() != nil {
		t.Fatalf("unexpected session filter: %v", store.filter)
	}
	// Patterns below the minimum count threshold are excluded.
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 2, 20); err != nil || !reflect.DeepEqual(proposals, want[:1]) {
		t.Fatalf("Suggest with least=2 returned %+v, err=%v", proposals, err)
	}
	// All approved commands were classified and cached under the profile detector key.
	if a.mines.key != a.reader(cfg).Key() || len(a.mines.verdicts) != 4 {
		t.Fatalf("cached %d verdicts under key %q", len(a.mines.verdicts), a.mines.key)
	}
}

// Verify Suggest scans full history with a single CallsNaming pass when days <= 0.
func TestSuggestReadsEveryCallWithoutAWindow(t *testing.T) {
	a, cfg, _ := approving(t, "")
	old := time.Now().Add(-1000 * 24 * time.Hour)
	store := &trafficStore{
		listed:  []*sessionsv1.Session{{Id: "s1", Profile: "default"}},
		calls:   []callRow{{"s1", replyText(t, shellCall(t, "c1", "docker restart old")), old}},
		results: []resultRow{{"s1", "c1", shellTool, approvedNote, old}},
	}
	proposals, err := a.Suggest(t.Context(), cfg, store, registryTools, 0, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(proposals) != 1 || proposals[0].Pattern != "docker restart *" {
		t.Fatalf("Suggest without window returned %+v", proposals)
	}
	if store.filter.GetActiveAfter() != nil || !slices.Equal(store.named, []string{shellTool}) {
		t.Fatalf("unexpected queries without window: filter=%v, named=%v", store.filter, store.named)
	}
	for _, since := range store.since {
		if !since.IsZero() {
			t.Fatalf("expected zero since timestamp, got %v", since)
		}
	}
}

// Verify Suggest skips store queries when no command-running tool exists for the profile.
func TestSuggestReadsNothingWithoutAToolThatRunsCommands(t *testing.T) {
	a, cfg, _ := approving(t, "")
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}}
	proposals, err := a.Suggest(t.Context(), cfg, store, []tools.Def{{Name: "read_page"}, {Name: "run_script", Runs: tools.RunsCode}}, 90, 1, 20)
	if err != nil || proposals != nil {
		t.Fatalf("Suggest returned %+v, err=%v; want nil", proposals, err)
	}
	if store.filter != nil || store.named != nil || store.held != nil {
		t.Fatal("Suggest unexpectedly queried store without command-running tools")
	}
	// Tools scoped to other profiles must also be ignored.
	other := []tools.Def{{Name: shellTool, Runs: tools.RunsCommands, Subject: "command", Profile: "other"}}
	if proposals, err := a.Suggest(t.Context(), cfg, store, other, 90, 1, 20); err != nil || proposals != nil || store.named != nil {
		t.Fatalf("tool for other profile was queried: proposals=%+v, err=%v, named=%v", proposals, err, store.named)
	}
}

// Verify Suggest stops immediately on store read failure.
func TestSuggestStopsAtAFailedRead(t *testing.T) {
	a, cfg, _ := approving(t, "")
	failure := errors.New("store unavailable")
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}, failing: failure}
	if _, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20); !errors.Is(err, failure) {
		t.Fatalf("expected store error %v, got %v", failure, err)
	}
	if store.held != nil {
		t.Fatal("ResultsHolding was queried after CallsNaming failed")
	}
}

// Verify proposals deduplicate examples, cap at exampleLimit, sort by count then pattern, and enforce least and limit.
func TestSuggestShowsThreeExamples(t *testing.T) {
	a, cfg, _ := approving(t, "")
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}}
	for i, command := range []string{"docker restart a", "docker restart b", "docker restart a", "docker restart c", "docker restart d",
		"docker stop a", "docker stop b", "docker kill a"} {
		id := fmt.Sprintf("c%d", i)
		store.calls = append(store.calls, callRow{"s1", replyText(t, shellCall(t, id, command)), time.Now()})
		store.results = append(store.results, resultRow{"s1", id, shellTool, approvedNote, time.Now()})
	}
	proposals, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got := proposalPatterns(proposals); !slices.Equal(got, []string{"docker restart *", "docker stop *", "docker kill *"}) {
		t.Fatalf("Suggest ordering = %v", got)
	}
	if proposals[0].Count != 5 || !slices.Equal(proposals[0].Examples, []string{"docker restart a", "docker restart b", "docker restart c"}) {
		t.Fatalf("unexpected top proposal %+v", proposals[0])
	}
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 2, 20); err != nil ||
		!slices.Equal(proposalPatterns(proposals), []string{"docker restart *", "docker stop *"}) {
		t.Fatalf("Suggest with least=2 returned %v, err=%v", proposalPatterns(proposals), err)
	}
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 1); err != nil ||
		!slices.Equal(proposalPatterns(proposals), []string{"docker restart *"}) {
		t.Fatalf("Suggest with limit=1 returned %v, err=%v", proposalPatterns(proposals), err)
	}
}

// proposalPatterns extracts Pattern from each proposal in order.
func proposalPatterns(proposals []Proposal) []string {
	out := make([]string, len(proposals))
	for i, p := range proposals {
		out[i] = p.Pattern
	}
	return out
}

// Verify approvedRun recognizes prompt/channel approval notes only on top-level result JSON objects.
func TestApprovedRunReadsTheNoteOfTheResult(t *testing.T) {
	for text, want := range map[string]bool{
		approvedNote: true,
		approvedNote + "\n\n[Subdirectory context discovered: x/AGENTS.md]":                                           true,
		`{"output": "", "approval": "Command required approval (x) and was approved by the user, then interrupted."}`: true,
		`{"output": "", "approval": "Command required approval (x) and was approved through telegram (ana)."}`:        true,
		`{"output": "", "approval": "Command was flagged (x) and auto-approved by smart approval."}`:                  false,
		ranNote:                              false,
		"BLOCKED: User denied this command.": false,
		`{"output": "Command required approval (x) and was approved by the user.", "exit_code": 0}`:                          false,
		`{"output": "was approved by the user", "approval": "Command was flagged (x) and auto-approved by smart approval."}`: false,
		`{"approval": "Command required approval (x) and was approved by the user. Then it ran again."}`:                     false,
		`{"approval": 7}`: false,
		`[{"approval": "Command required approval (x) and was approved by the user."}]`: false,
		" " + approvedNote: false,
	} {
		if got := approvedRun(text); got != want {
			t.Errorf("approvedRun(%q) = %v, want %v", text, got, want)
		}
	}
}

// Verify Suggest only counts approvals tied to matching session, command-running tool, non-ambiguous call ID, and active time window.
func TestSuggestCountsOnlyApprovalsOfTheCallItself(t *testing.T) {
	a, cfg, _ := approving(t, "")
	now := time.Now()
	cutoff := now.Add(-90 * 24 * time.Hour)
	malformed := storedCall{ID: "c9"}
	malformed.Function.Name, malformed.Function.Arguments = shellTool, "[]"
	store := &trafficStore{
		listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}, {Id: "s2", Profile: "default"}},
		calls: []callRow{
			{"s1", replyText(t, shellCall(t, "call_0", "/opt/x/docker kill web")), now},
			{"s1", replyText(t, shellCall(t, "call_0", "docker restart web")), now},
			{"s1", replyText(t, shellCall(t, "derived", "docker restart web")), now},
			{"s1", replyText(t, shellCall(t, "derived", "docker restart web")), now},
			{"s1", replyText(t, shellCall(t, "call_1", "docker stop web")), now},
			// Call predates the window in another session that used the same call ID for another command.
			{"s2", replyText(t, shellCall(t, "call_7", "docker kill web")), cutoff.Add(-time.Minute)},
			{"s1", replyText(t, shellCall(t, "call_7", "docker stop db")), now},
			// Approved only on another tool's result or in another session.
			{"s1", replyText(t, shellCall(t, "call_f", "docker kill api")), now},
			{"s1", replyText(t, shellCall(t, "call_g", "docker kill cache")), now},
			{"s1", replyText(t, malformed), now.Add(-200 * 24 * time.Hour)},
		},
		results: []resultRow{
			{"s1", "call_0", shellTool, ranNote, now},
			{"s1", "call_0", shellTool, approvedNote, now},
			{"s1", "derived", shellTool, ranNote, now},
			{"s1", "derived", shellTool, approvedNote, now},
			{"s1", "call_1", shellTool, approvedNote, now},
			{"s2", "call_7", shellTool, approvedNote, cutoff.Add(time.Minute)},
			{"s1", "call_7", shellTool, ranNote, now},
			{"s1", "call_f", "read_page", approvedNote, now},
			{"s2", "call_g", shellTool, approvedNote, now},
		},
	}
	proposals, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := a.reader(cfg).Dangerous("docker restart web")
	want := []Proposal{
		{Pattern: "docker restart *", Kind: "glob", Count: 1, Classes: []string{lifecycle}, Examples: []string{"docker restart web"}},
		{Pattern: "docker stop *", Kind: "glob", Count: 1, Classes: []string{lifecycle}, Examples: []string{"docker stop web"}},
	}
	if !reflect.DeepEqual(proposals, want) {
		t.Fatalf("Suggest returned\n%+v\nwant\n%+v", proposals, want)
	}
}

// Verify judge only proposes exact `<program> <subcommand> *` globs for proposable classes and skips multiline, compound, or non-system paths.
func TestJudgeProposesOnlyTheGlobsOfTheProposableKinds(t *testing.T) {
	a, cfg, _ := approving(t, "")
	r := a.reader(cfg)
	for kind := range proposable {
		if !slices.ContainsFunc([]string{"docker restart web", "docker stop web", "docker kill web"}, func(command string) bool {
			return r.Dangerous(command) == kind
		}) {
			t.Errorf("detector flagged no sample command for proposable class %q", kind)
		}
	}
	for command, want := range map[string]string{
		"docker restart web":                "docker restart *",
		"docker stop api":                   "docker stop *",
		"/usr/bin/docker kill cache":        "/usr/bin/docker kill *",
		"/snap/bin/docker restart web":      "/snap/bin/docker restart *",
		"/opt/x/docker restart web":         "",
		"/usr/local/bin/docker restart web": "",
		"docker compose restart web":        "",
		"timeout 30 docker restart web":     "",
		"docker -H tcp://h restart web":     "",
		"docker restart\nweb":               "",
		"docker restart web && ls":          "",
		"ls -la":                            "",
	} {
		v := judge(r, command)
		if got := v.pattern; v.proposes != (want != "") || got != want {
			t.Errorf("judge(%q) = (proposes=%v, pattern=%q), want %q", command, v.proposes, got, want)
		}
	}
}

// Verify example trims whitespace and truncates commands past exampleChars with "...".
func TestExampleCutsALongCommand(t *testing.T) {
	long := "docker restart " + strings.Repeat("w", 200)
	if got := example(long); len([]rune(got)) != exampleChars || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, long[:exampleChars-3]) {
		t.Errorf("example(long) = %q", got)
	}
	if got := example("  docker restart web  "); got != "docker restart web" {
		t.Errorf("example(short) = %q", got)
	}
	exact := strings.Repeat("x", exampleChars)
	if got := example(exact); got != exact {
		t.Errorf("example(exact) = %q", got)
	}
}

// Verify proposal examples mask secrets and unprintable runes and drop suggestions where the glob pattern would leak a credential.
func TestProposalsShowTheirCommandsMasked(t *testing.T) {
	a, cfg, _ := approving(t, "")
	const token = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"
	const held = "Kq7vXw2mZr9pL4tN"
	const origin = "approvals-suggest-test"
	redact.Publish(cfg.Profile(), origin, map[string]string{"DEPLOY_PASSWORD": held}, redact.Least)
	t.Cleanup(func() { redact.Publish(cfg.Profile(), origin, nil, redact.Least) })
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}}
	for i, command := range []string{"docker restart https://x-access-token:" + token + "@github.com/org/repo.git", "docker stop " + held,
		"GITHUB_TOKEN=" + token + " docker restart web", "/opt/" + token + "/docker restart web"} {
		id := fmt.Sprintf("c%d", i)
		store.calls = append(store.calls, callRow{"s1", replyText(t, shellCall(t, id, command)), time.Now()})
		store.results = append(store.results, resultRow{"s1", id, shellTool, approvedNote, time.Now()})
	}
	proposals, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got := proposalPatterns(proposals); !slices.Equal(got, []string{"docker restart *", "docker stop *"}) {
		t.Fatalf("Suggest proposed %v", got)
	}
	restart, stop := proposals[0].Examples, proposals[1].Examples
	if len(restart) != 1 || strings.Contains(restart[0], token) || !strings.HasPrefix(restart[0], "docker restart https://x-access-token") {
		t.Errorf("token not masked in restart example: %q", restart)
	}
	if len(stop) != 1 || stop[0] != "docker stop "+redact.SourceMark {
		t.Errorf("profile secret not masked in stop example: %q", stop)
	}
	for _, p := range proposals {
		if strings.Contains(p.Pattern, token) || strings.Contains(p.Pattern, held) {
			t.Errorf("proposed pattern leaked secret: %q", p.Pattern)
		}
	}
	lifecycle := a.reader(cfg).Dangerous("docker restart web")
	// Reject patterns affected by redaction so masked tokens cannot turn into literal wildcards.
	if c, ok := proposed(cfg.Profile(), verdict{proposes: true, description: lifecycle, pattern: token + " restart *",
		folded: token + " restart web"}); ok {
		t.Errorf("proposed pattern overlapping redacted token: %+v", c)
	}
	if _, ok := proposed(cfg.Profile(), verdict{description: lifecycle, pattern: "docker restart *", folded: "docker restart web"}); ok {
		t.Error("non-proposing verdict returned ok=true")
	}
	// Left-to-right isolate rune is invisible unless normalized for display.
	isolate := rune(0x2066)
	hidden := "docker kill web" + string(isolate)
	c, ok := proposed(cfg.Profile(), verdict{proposes: true, description: lifecycle, pattern: "docker kill *", folded: hidden})
	if !ok || c.pattern != "docker kill *" || c.description != lifecycle || c.example == hidden || strings.ContainsRune(c.example, isolate) ||
		!strings.HasPrefix(c.example, "docker kill web") {
		t.Errorf("hidden rune not sanitized in example: %+v, ok=%v", c, ok)
	}
}

// Verify incomplete scans, registry writes, and destructive container commands are never proposed.
func TestRiskyKindsAreNeverProposed(t *testing.T) {
	a, cfg, _ := approving(t, "")
	r := a.reader(cfg)
	if !unsafeClass().MatchString(detect.ScanIncomplete) {
		t.Errorf("unsafeClass missed incomplete scan class %q", detect.ScanIncomplete)
	}
	for _, command := range []string{`reg add HKCU\Environment /v ICEBATH_TEST /t REG_SZ /d x /f`, `regedit /s settings.reg`,
		"setx PATH x", "docker rm -f web", "docker volume prune -f", "docker container prune -f", "docker system prune -af",
		"podman system reset -f", "docker compose down"} {
		description := r.Dangerous(command)
		if description == "" {
			t.Errorf("expected dangerous classification for %q", command)
			continue
		}
		if v := judge(r, command); v.proposes {
			t.Errorf("judge(%q) (class %q) unexpectedly proposed %q", command, description, v.pattern)
		}
		if _, known := proposable[description]; known {
			t.Errorf("destructive class %q for %q must not be proposable", description, command)
		}
	}
}

// Verify commandOf reads def.Subject when set or falls back to the first non-empty string argument.
func TestCommandOfReadsTheArgumentTheToolNames(t *testing.T) {
	named := tools.Def{Name: shellTool, Subject: "command"}
	unnamed := tools.Def{Name: shellTool}
	cases := []struct {
		def             tools.Def
		arguments, want string
	}{
		{named, `{"workdir": "/srv", "command": "make all\nmake check"}`, "make all\nmake check"},
		{named, `{"workdir": "/srv"}`, ""},
		{named, `{"command": "   "}`, ""},
		{named, `{"command": 7}`, ""},
		{unnamed, `{"timeout": 5, "line": "ls -la", "other": "pwd"}`, "ls -la"},
		{unnamed, ``, ""},
		{named, `["make"]`, ""},
		{named, `not json`, ""},
	}
	for _, c := range cases {
		if got := commandOf(c.def, c.arguments); got != c.want {
			t.Errorf("commandOf(%s) = %q, want %q", c.arguments, got, c.want)
		}
	}
}

// Verify bareID strips the trailing bridge item ID after '|'.
func TestBareIDCutsAtTheBar(t *testing.T) {
	for id, want := range map[string]string{"call_1|fc_2": "call_1", " call_1 ": "call_1", "|fc_2": "|fc_2", "": ""} {
		if got := bareID(id); got != want {
			t.Errorf("bareID(%q) = %q, want %q", id, got, want)
		}
	}
}

// Verify mines caches verdicts for a single reader key and evicts older entries on budget overflow or key change.
func TestMinesKeepOneReaderWithinTheBudget(t *testing.T) {
	var m mines
	full := make(map[string]verdict, minedBudget)
	for i := range minedBudget {
		full[fmt.Sprintf("command %d", i)] = verdict{}
	}
	m.keep("reader", full)
	if m.key != "reader" || len(m.verdicts) != minedBudget {
		t.Fatalf("full budget stored %d verdicts under key %q", len(m.verdicts), m.key)
	}
	// Updating an existing entry does not grow the map past budget.
	m.keep("reader", map[string]verdict{"command 0": {proposes: true}})
	if len(m.verdicts) != minedBudget || !m.verdicts["command 0"].proposes {
		t.Fatalf("updating existing verdict resulted in %d entries", len(m.verdicts))
	}
	m.keep("reader", map[string]verdict{"one more": {}})
	if _, ok := m.verdicts["one more"]; !ok || len(m.verdicts) != 1 {
		t.Fatalf("overflow eviction resulted in %d entries", len(m.verdicts))
	}
	m.keep("other reader", map[string]verdict{"a": {}, "b": {}})
	if m.key != "other reader" || len(m.verdicts) != 2 {
		t.Fatalf("key switch resulted in %d entries under key %q", len(m.verdicts), m.key)
	}
	// Cached verdicts from another reader key are not reused.
	got, err := m.judged(t.Context(), func() *detect.Reader { return detect.New(detect.Options{Profile: "default"}) }, []string{"a"})
	if err != nil || len(got) != 1 || m.key == "other reader" {
		t.Fatalf("judged with new reader key returned got=%v, err=%v, key=%q", got, err, m.key)
	}
}
