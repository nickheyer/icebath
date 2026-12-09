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

	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Name of a synthetic tool that runs commands. Suggest knows it only from the tool's definition
const shellTool = "run_shell"

// Tools of a registry: one that reads pages and runs nothing, the one that runs commands, whose command is its command argument, and one
// that runs code
var registryTools = []tools.Def{{Name: "read_page"}, {Name: shellTool, Runs: tools.RunsCommands, Subject: "command"},
	{Name: "run_script", Runs: tools.RunsCode, Subject: "code"}}

// A stored assistant reply with tool calls: its session, the stored text of its calls and its time
type callRow struct {
	session, calls string
	at             time.Time
}

// A stored tool result: its session, call id, tool, text and time
type resultRow struct {
	session, call, tool, text string
	at                        time.Time
}

// A store of a few sessions and their tool traffic that answers the reads Suggest makes the way the store does, and keeps what each read
// asked. Any other read reaches the nil store it holds, so a test that makes one fails
type trafficStore struct {
	sessions.Store
	listed  []*sessionsv1.Session
	calls   []callRow
	results []resultRow
	// failing is what the reads of the calls answer when it is set
	failing error

	filter *sessionsv1.Filter
	// named holds the word of each read of the calls, held the words of each read of the results, and since the time of each read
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

// toolCall returns a call of the tool under the id with the text under the argument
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

// shellCall returns a call of the tool that runs commands under the id, running the command
func shellCall(t *testing.T, id, command string) storedCall {
	t.Helper()
	return toolCall(t, id, shellTool, "command", command)
}

// replyText returns the text the store keeps for the tool calls of one reply
func replyText(t *testing.T, calls ...storedCall) string {
	t.Helper()
	text, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// What the terminal tool stores for a run a person approved at the prompt, and for a run nobody had to approve
const (
	approvedNote = `{"output": "done", "exit_code": 0, "approval": "Command required approval (flagged) and was approved by the user."}`
	ranNote      = `{"output": "done", "exit_code": 0}`
)

// A proposal counts only the calls a person approved at the prompt: a result of the call's own session under its id holds the note the
// gate gives such a run. The window is read from the whole store, never session by session: once for the calls of the tool that runs
// commands, which the tool's definition names, once for the results that hold an approval note, and once for every call ever stored, which
// counts the ids. Only the profile's sessions count, a call stored twice counts once, and a call older than the window is left out
// (upstream test_scan_finds_approved_dangerous_commands, test_a_call_compaction_carried_forward_counts_once,
// test_a_legacy_composite_call_id_matches_its_bare_result_id, test_days_window_filters_old_history)
func TestSuggestReadsTheWindowAndTheHistoryOnceEach(t *testing.T) {
	a, cfg, _ := approving(t, "")
	now := time.Now()
	store := &trafficStore{
		listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}, {Id: "s2", Profile: "default"}, {Id: "s9", Profile: "other"}},
		calls: []callRow{
			{"s1", replyText(t, shellCall(t, "c1", "docker restart web")), now.Add(-2 * time.Hour)},
			// The copy a compaction stored of the same reply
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
		t.Fatalf("the reader flags docker restart as %q and docker kill as %q", lifecycle, a.reader(cfg).Dangerous("docker kill cache"))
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
		t.Fatalf("Suggest proposed\n%+v\nrather than\n%+v", proposals, want)
	}
	if !slices.Equal(store.named, []string{shellTool, shellTool}) || len(store.held) != 1 || !slices.Equal(store.held[0], []string{approvalKey}) {
		t.Fatalf("Suggest read the calls naming %v and the results holding %v", store.named, store.held)
	}
	// The calls and the results of the window are read from ninety days back, and the calls that count the ids from the start
	if len(store.since) != 3 || !store.since[2].IsZero() {
		t.Fatalf("Suggest read from %v", store.since)
	}
	for _, since := range store.since[:2] {
		if since.Before(before.Add(-90*24*time.Hour)) || since.After(after.Add(-90*24*time.Hour)) {
			t.Fatalf("Suggest read from %v, not ninety days back", since)
		}
	}
	if store.filter.GetProfile() != "default" || store.filter.GetActiveAfter() != nil {
		t.Fatalf("Suggest listed the sessions with %v", store.filter)
	}
	// The least count leaves a pattern approved once out
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 2, 20); err != nil || !reflect.DeepEqual(proposals, want[:1]) {
		t.Fatalf("with a least count of 2 Suggest proposed %+v, %v", proposals, err)
	}
	// Each approved command was judged once by the profile's reader, the one that proposes nothing too, and the verdicts are kept for the
	// next call
	if a.mines.key != a.reader(cfg).Key() || len(a.mines.verdicts) != 4 {
		t.Fatalf("the verdicts kept are %d under %q", len(a.mines.verdicts), a.mines.key)
	}
}

// Without a window every approved call the store holds counts, the store is read from the start, and the one read of the calls counts the
// ids too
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
		t.Fatalf("without a window Suggest proposed %+v", proposals)
	}
	if store.filter.GetActiveAfter() != nil || !slices.Equal(store.named, []string{shellTool}) {
		t.Fatalf("without a window the sessions were listed with %v and the calls read %v", store.filter, store.named)
	}
	for _, since := range store.since {
		if !since.IsZero() {
			t.Fatalf("without a window the store was read from %v", since)
		}
	}
}

// A registry with no tool that runs commands has no commands to mine, so nothing is read
func TestSuggestReadsNothingWithoutAToolThatRunsCommands(t *testing.T) {
	a, cfg, _ := approving(t, "")
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}}
	proposals, err := a.Suggest(t.Context(), cfg, store, []tools.Def{{Name: "read_page"}, {Name: "run_script", Runs: tools.RunsCode}}, 90, 1, 20)
	if err != nil || proposals != nil {
		t.Fatalf("Suggest proposed %+v, %v", proposals, err)
	}
	if store.filter != nil || store.named != nil || store.held != nil {
		t.Fatal("Suggest read the store without a tool that runs commands")
	}
	// A tool that runs commands for another profile alone is not the profile's
	other := []tools.Def{{Name: shellTool, Runs: tools.RunsCommands, Subject: "command", Profile: "other"}}
	if proposals, err := a.Suggest(t.Context(), cfg, store, other, 90, 1, 20); err != nil || proposals != nil || store.named != nil {
		t.Fatalf("a tool of another profile was read: %+v, %v, %v", proposals, err, store.named)
	}
}

// A read that fails stops Suggest with its error, and nothing is read after it
func TestSuggestStopsAtAFailedRead(t *testing.T) {
	a, cfg, _ := approving(t, "")
	failure := errors.New("the store is gone")
	store := &trafficStore{listed: []*sessionsv1.Session{{Id: "s1", Profile: "default"}}, failing: failure}
	if _, err := a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 20); !errors.Is(err, failure) {
		t.Fatalf("a failed read gave %v", err)
	}
	if store.held != nil {
		t.Fatal("the results were read after the calls failed")
	}
}

// A proposal counts every command approved like it and shows the first three of them, each once, ranked by count and then by glob, and the
// least count leaves out a glob approved fewer times (upstream test_ranking_orders_by_frequency, test_min_count_threshold)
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
		t.Fatalf("Suggest ranked %v", got)
	}
	if proposals[0].Count != 5 || !slices.Equal(proposals[0].Examples, []string{"docker restart a", "docker restart b", "docker restart c"}) {
		t.Fatalf("Suggest proposed %+v", proposals[0])
	}
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 2, 20); err != nil ||
		!slices.Equal(proposalPatterns(proposals), []string{"docker restart *", "docker stop *"}) {
		t.Fatalf("with a least count of 2 Suggest proposed %v, %v", proposalPatterns(proposals), err)
	}
	if proposals, err = a.Suggest(t.Context(), cfg, store, registryTools, 90, 1, 1); err != nil ||
		!slices.Equal(proposalPatterns(proposals), []string{"docker restart *"}) {
		t.Fatalf("with a limit of 1 Suggest proposed %v, %v", proposalPatterns(proposals), err)
	}
}

// proposalPatterns returns the glob of each proposal, in order
func proposalPatterns(proposals []Proposal) []string {
	out := make([]string, len(proposals))
	for i, p := range proposals {
		out[i] = p.Pattern
	}
	return out
}

// Only the note the gate gives a run a person approved counts, read from the result's own JSON object: a run that smart approval, an
// allowlist entry or a mode that asks nothing let through leaves another note or none, and the command's output never stands in for it.
// Text appended after the object leaves the note, and a run cut short keeps it (upstream test_only_a_persons_approval_counts,
// test_text_appended_after_the_result_keeps_its_approval, test_an_approved_run_that_was_interrupted_counts)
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

// A call id that two different commands used never counts, since a result under it could answer either, while an id stored again with the
// same command is one approved command. A result pairs only with a call of its own session and of the tool that runs commands, and an
// approval in the window lends nothing to a call that shares its id from before it. A call whose arguments are no object reads as no command
// and stops nothing (upstream test_a_call_id_used_by_two_commands_never_counts,
// test_an_approval_whose_call_predates_the_window_is_not_lent_to_another_command, test_an_approval_note_on_another_tools_result_never_counts,
// test_an_approval_from_another_session_never_counts, test_a_malformed_call_older_than_the_window_does_not_stop_the_scan)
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
			// Approved under an id whose call is before the window, in another session that used it for another command
			{"s2", replyText(t, shellCall(t, "call_7", "docker kill web")), cutoff.Add(-time.Minute)},
			{"s1", replyText(t, shellCall(t, "call_7", "docker stop db")), now},
			// Approved only on the result of another tool, and only in another session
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
		t.Fatalf("Suggest proposed\n%+v\nrather than\n%+v", proposals, want)
	}
}

// A command proposes only the glob of its kind's shape: a docker container restart, stop or kill, by name or from a system folder root
// owns, and only when the allowlist check would let that glob approve the command as it was written. Another kind, a wider or longer glob,
// a folder the agent can write, a command of several lines and a compound command propose nothing (upstream
// test_classes_whose_key_approves_too_much_are_not_proposed, test_a_command_without_a_glob_of_its_class_shape_is_not_proposed,
// test_an_absolute_docker_path_in_a_system_bin_dir_keeps_its_glob, test_an_absolute_docker_path_the_agent_could_write_is_not_proposed,
// test_glob_that_cannot_match_its_source_is_not_proposed, test_proposal_counts_only_commands_the_runtime_would_approve,
// test_every_proposable_class_is_one_the_detector_produces)
func TestJudgeProposesOnlyTheGlobsOfTheProposableKinds(t *testing.T) {
	a, cfg, _ := approving(t, "")
	r := a.reader(cfg)
	for kind := range proposable {
		if !slices.ContainsFunc([]string{"docker restart web", "docker stop web", "docker kill web"}, func(command string) bool {
			return r.Dangerous(command) == kind
		}) {
			t.Errorf("no command the detector flags is of the proposable kind %q", kind)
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
			t.Errorf("judge(%q) proposes %v with %q, want %q", command, v.proposes, got, want)
		}
	}
}

// An example keeps a hundred characters of the command, the last three of them dots when it was cut
func TestExampleCutsALongCommand(t *testing.T) {
	long := "docker restart " + strings.Repeat("w", 200)
	if got := example(long); len([]rune(got)) != exampleChars || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, long[:exampleChars-3]) {
		t.Errorf("a long command shows as %q", got)
	}
	if got := example("  docker restart web  "); got != "docker restart web" {
		t.Errorf("a short command shows as %q", got)
	}
	exact := strings.Repeat("x", exampleChars)
	if got := example(exact); got != exact {
		t.Errorf("a command of exactly the limit shows as %q", got)
	}
}

// A proposal shows its commands as every approval display shows them: a credential a command carries masked with the shape of the command
// kept, a value held for the profile masked by its mark, and a code point that could hide part of it made visible. A command whose glob
// would keep a credential is never proposed (upstream test_render_masks_credential_in_example_line,
// test_json_payload_masks_credential_in_examples, test_credential_in_glob_tokens_is_not_proposed)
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
		t.Errorf("a command carrying a token shows as %q", restart)
	}
	if len(stop) != 1 || stop[0] != "docker stop "+redact.SourceMark {
		t.Errorf("a command holding a value held for the profile shows as %q", stop)
	}
	for _, p := range proposals {
		if strings.Contains(p.Pattern, token) || strings.Contains(p.Pattern, held) {
			t.Errorf("a proposed glob keeps a secret: %q", p.Pattern)
		}
	}
	lifecycle := a.reader(cfg).Dangerous("docker restart web")
	// A glob the masking reaches is no glob of the command as it is masked, so it is not proposed
	if c, ok := proposed(cfg.Profile(), verdict{proposes: true, description: lifecycle, pattern: token + " restart *",
		folded: token + " restart web"}); ok {
		t.Errorf("a glob keeping a token was proposed as %+v", c)
	}
	if _, ok := proposed(cfg.Profile(), verdict{description: lifecycle, pattern: "docker restart *", folded: "docker restart web"}); ok {
		t.Error("a verdict that proposes nothing was proposed")
	}
	// A left-to-right isolate, which renders as nothing
	isolate := rune(0x2066)
	hidden := "docker kill web" + string(isolate)
	c, ok := proposed(cfg.Profile(), verdict{proposes: true, description: lifecycle, pattern: "docker kill *", folded: hidden})
	if !ok || c.pattern != "docker kill *" || c.description != lifecycle || c.example == hidden || strings.ContainsRune(c.example, isolate) ||
		!strings.HasPrefix(c.example, "docker kill web") {
		t.Errorf("a command holding a hidden code point shows as %+v, %v", c, ok)
	}
}

// Kinds no glob may approve for good are never proposed, whatever proposable holds: a command the scan could not read to its end, the
// registry writes, which outlive the session that approved them, and the docker kinds that destroy containers or their data (upstream
// test_approvals_suggest_never_proposes_an_unread_command, the registry write rows, test_destruction_classes_are_never_proposed_for_the_allowlist)
func TestRiskyKindsAreNeverProposed(t *testing.T) {
	a, cfg, _ := approving(t, "")
	r := a.reader(cfg)
	if !unsafeClass.MatchString(detect.ScanIncomplete) {
		t.Errorf("a command the scan could not read to its end could be proposed as %q", detect.ScanIncomplete)
	}
	for _, command := range []string{`reg add HKCU\Environment /v ICEBATH_TEST /t REG_SZ /d x /f`, `regedit /s settings.reg`,
		"setx PATH x", "docker rm -f web", "docker volume prune -f", "docker container prune -f", "docker system prune -af",
		"podman system reset -f", "docker compose down"} {
		description := r.Dangerous(command)
		if description == "" {
			t.Errorf("%q is not flagged", command)
			continue
		}
		if v := judge(r, command); v.proposes {
			t.Errorf("%q, flagged as %q, proposes %q", command, description, v.pattern)
		}
		if _, known := proposable[description]; known {
			t.Errorf("%q is of the proposable kind %q", command, description)
		}
	}
}

// The command of a call is the argument the tool names as what it works on, or the first text argument of a tool that names none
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
			t.Errorf("the command of %s is %q, want %q", c.arguments, got, c.want)
		}
	}
}

// A call pairs with its result by the id before the bar a bridge writes
func TestBareIDCutsAtTheBar(t *testing.T) {
	for id, want := range map[string]string{"call_1|fc_2": "call_1", " call_1 ": "call_1", "|fc_2": "|fc_2", "": ""} {
		if got := bareID(id); got != want {
			t.Errorf("the bare id of %q is %q, want %q", id, got, want)
		}
	}
}

// The verdicts kept belong to one reader and never pass the budget: another reader's verdicts replace them, and verdicts that would pass
// the budget replace them too
func TestMinesKeepOneReaderWithinTheBudget(t *testing.T) {
	var m mines
	full := make(map[string]verdict, minedBudget)
	for i := range minedBudget {
		full[fmt.Sprintf("command %d", i)] = verdict{}
	}
	m.keep("reader", full)
	if m.key != "reader" || len(m.verdicts) != minedBudget {
		t.Fatalf("a full budget kept %d verdicts under %q", len(m.verdicts), m.key)
	}
	// Verdicts the store holds already add nothing, so they fit
	m.keep("reader", map[string]verdict{"command 0": {proposes: true}})
	if len(m.verdicts) != minedBudget || !m.verdicts["command 0"].proposes {
		t.Fatalf("a verdict given again left %d verdicts", len(m.verdicts))
	}
	m.keep("reader", map[string]verdict{"one more": {}})
	if _, ok := m.verdicts["one more"]; !ok || len(m.verdicts) != 1 {
		t.Fatalf("a verdict past the budget left %d verdicts", len(m.verdicts))
	}
	m.keep("other reader", map[string]verdict{"a": {}, "b": {}})
	if m.key != "other reader" || len(m.verdicts) != 2 {
		t.Fatalf("another reader's verdicts left %d verdicts under %q", len(m.verdicts), m.key)
	}
	// A verdict another reader gave is not given for this one
	got, err := m.judged(t.Context(), func() *detect.Reader { return detect.New(detect.Options{Profile: "default"}) }, []string{"a"})
	if err != nil || len(got) != 1 || m.key == "other reader" {
		t.Fatalf("a command another reader judged gave %v, %v, under %q", got, err, m.key)
	}
}
