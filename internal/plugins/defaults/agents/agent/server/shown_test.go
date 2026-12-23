package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Verify model rejection warnings preserve unexpanded ${NAME} placeholders.
func TestTheRefusedSubagentModelIsNamedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: delegationconfig.Key, Title: "Subagents", Settings: []config.Setting{
		{Key: delegationconfig.Model, Title: "Model", Default: ""},
		{Key: delegationconfig.Provider, Title: "Provider", Default: ""},
		{Key: delegationconfig.Fallbacks, Title: "Fallbacks", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_MODEL", "secret-model-name")
	t.Setenv("ICEBATH_TEST_PROVIDER", "secret-provider-name")
	if err := cfg.Set(delegationconfig.Model, "${ICEBATH_TEST_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(delegationconfig.Provider, "${ICEBATH_TEST_PROVIDER}"); err != nil {
		t.Fatal(err)
	}
	// Match against the configured ${NAME} model name.
	results := []*entry{{Status: "failed", Error: "secret-model-name is not a valid model ID"}}
	said := strings.Join(newTestAgent(t, nil, nil).modelRejected(cfg, results), "\n")
	if !strings.Contains(said, `"${ICEBATH_TEST_MODEL}"`) || !strings.Contains(said, `"${ICEBATH_TEST_PROVIDER}"`) ||
		strings.Contains(said, "secret-model-name") || strings.Contains(said, "secret-provider-name") {
		t.Fatalf("warning = %q", said)
	}
}

// Verify chat display helpers return unexpanded ${NAME} strings while resolved settings expand variables.
func TestChoicesOfTheChatAreSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent", Settings: []config.Setting{
		{Key: agentconfig.ReasoningEffort, Title: "Reasoning effort", Default: ""},
		{Key: agentconfig.BusyInputMode, Title: "Messages while busy", Default: agentconfig.BusySteer},
	}}})
	// Wire minimal registries so ownEffort can resolve session routes.
	providers := &provider.Registry{}
	catalog := models.New(cfg, providers)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	a := newTestAgent(t, cfg, nil)
	a.providers, a.transports, a.credentials, a.models = providers, &transport.Registry{}, &credentials.Registry{}, &catalog.Registry
	r := &run{profile: "default"}
	if a.shownBusy(r) != agentconfig.BusyTitle(agentconfig.BusySteer) {
		t.Fatalf("default shownBusy = %q", a.shownBusy(r))
	}
	t.Setenv("ICEBATH_TEST_EFFORT", "high")
	t.Setenv("ICEBATH_TEST_BUSY", agentconfig.BusyQueue)
	if err := cfg.Set(agentconfig.ReasoningEffort, "${ICEBATH_TEST_EFFORT}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(agentconfig.BusyInputMode, "${ICEBATH_TEST_BUSY}"); err != nil {
		t.Fatal(err)
	}
	if a.ownEffort(r) != "high" || a.settings(r).GetString(agentconfig.BusyInputMode) != agentconfig.BusyQueue {
		t.Fatalf("resolved effort=%q busy=%q", a.ownEffort(r), a.settings(r).GetString(agentconfig.BusyInputMode))
	}
	if a.shownEffort(r) != "${ICEBATH_TEST_EFFORT}" || a.shownBusy(r) != "${ICEBATH_TEST_BUSY}" {
		t.Fatalf("shown effort=%q busy=%q", a.shownEffort(r), a.shownBusy(r))
	}
	// Subagent effort displays as its human-readable title.
	r.effort = "low"
	if a.shownEffort(r) != effortWords("low") {
		t.Fatalf("subagent shownEffort = %q", a.shownEffort(r))
	}
}

// Verify that a busy notice becomes the chat event with the tip for its outcome, that an editor's own commands get its answer, and
// that the /diff mode words, the nudge kinds, and the compaction triggers read as written.
func TestBusyTipsEditorActionsAndWords(t *testing.T) {
	for kind, want := range map[agentv1.NoticeKind]gateway.Event{
		agentv1.NoticeKind_NOTICE_KIND_QUEUED:     {Taken: gateway.TakenQueued, Tip: queuedTip},
		agentv1.NoticeKind_NOTICE_KIND_STOPPING:   {Taken: gateway.TakenStopping, Tip: stoppingTip},
		agentv1.NoticeKind_NOTICE_KIND_REDIRECTED: {Taken: gateway.TakenRedirected, Tip: redirectedTip},
		agentv1.NoticeKind_NOTICE_KIND_STEERED:    {Taken: gateway.TakenSteered, Tip: steeredTip},
	} {
		notice := &agentv1.Notice{Kind: kind, Text: takenWords(lang.English(), kind, "fix the test"), Steered: "fix the test"}
		got, shown := chatEvent(notedEvent(notice))
		if !shown || got.Taken != want.Taken || got.Tip != want.Tip {
			t.Errorf("chatEvent(%s) = %q with the tip %q, shown %v, want %q with the tip %q", kind, got.Taken, got.Tip, shown, want.Taken,
				want.Tip)
		}
	}
	// A failure and a warning reach a chat marked as the server's own words there, and a command's answer is short.
	for notice, want := range map[*agentv1.Notice]gateway.Event{
		{Kind: agentv1.NoticeKind_NOTICE_KIND_FAILED, Text: "The provider failed."}: {Notice: "✗ The provider failed.", Failed: true, Warning: true},
		{Kind: agentv1.NoticeKind_NOTICE_KIND_WARNING, Text: "A fallback answers."}: {Notice: "⚠ A fallback answers.", Warning: true},
		{Kind: agentv1.NoticeKind_NOTICE_KIND_ANSWERED, Text: answeredText("/x", "Done."), Command: "/x"}: {Notice: answeredText("/x", "Done."),
			Short: true},
		{Kind: agentv1.NoticeKind_NOTICE_KIND_REFUSED, Text: answeredText("/x", "No."), Command: "/x"}: {Notice: answeredText("/x", "✗ No."),
			Short: true},
	} {
		got, shown := chatEvent(notedEvent(notice))
		if !shown || got.Notice != want.Notice || got.Failed != want.Failed || got.Warning != want.Warning || got.Short != want.Short {
			t.Errorf("chatEvent(%s %q) = %+v, want %+v", notice.GetKind(), notice.GetText(), got, want)
		}
	}
	if words := takenWords(lang.English(), agentv1.NoticeKind_NOTICE_KIND_STEERED, "fix the test"); words != "The agent reads your message at "+
		"its next step: “fix the test”." {
		t.Errorf("steered words = %q", words)
	}
	if want := "💡 Tip: your message was queued rather than interrupting the reply. Send /busy interrupt to make new messages interrupt " +
		"the reply right away, or /busy status to see the current mode. This tip shows once."; queuedTip != want {
		t.Errorf("queued tip = %q, want %q", queuedTip, want)
	}
	answer, own := editorAnswer("  /Fork now")
	if want := "/fork is your editor's action here: use its fork session action to continue in a copy of this session."; !own || answer != want {
		t.Errorf("editorAnswer(/Fork now) = %q, %v, want %q", answer, own, want)
	}
	for _, text := range []string{"/model", "fork", "/branches"} {
		if _, own := editorAnswer(text); own {
			t.Errorf("editorAnswer(%q) answered, want it left to the agent", text)
		}
	}
	actions := Editors{}.EditorActions()
	if !slices.Equal(actions, []string{"branch", "fork"}) {
		t.Errorf("EditorActions = %q, want branch and fork", actions)
	}
	actions[0] = "changed"
	if again := (Editors{}).EditorActions(); again[0] != "branch" {
		t.Errorf("EditorActions after a caller changed its copy = %q, want branch first", again)
	}
	for flag, want := range map[string]string{"cached": "staged", "--staged": "staged", "--all": "all", "head": "all", "session": "session",
		"--stat": "", "readme.md": ""} {
		if got := diffMode(flag); got != want {
			t.Errorf("diffMode(%q) = %q, want %q", flag, got, want)
		}
	}
	for kind, want := range map[string]string{NudgePromise: "a promise of work", NudgePlan: "a plan that was only in its reasoning",
		NudgeVerify: ""} {
		if got := endedOn(kind); got != want {
			t.Errorf("endedOn(%q) = %q, want %q", kind, got, want)
		}
	}
	for trigger, want := range map[string]string{"preflight": "turn_start_threshold", cleanupTrigger: "gateway_hygiene", "manual": ""} {
		if got := attemptTrigger(trigger); got != want {
			t.Errorf("attemptTrigger(%q) = %q, want %q", trigger, got, want)
		}
	}
}

// An event is published once with English tool labels, and each reader is handed it with the labels in its own language: a live
// event, a replayed one and a page of the events RPC read the same for one reader, and the published event is never changed.
func TestEachReaderGetsToolLabelsInItsOwnLanguage(t *testing.T) {
	a := newTestAgent(t, nil, nil)
	a.tools = new(tools.Registry)
	a.tools.Register(forkTools{{Name: "read_notes", Title: "Read notes", Subject: "path"}})
	german := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"tool:read_notes:title": {Text: "Notizen lesen"},
	})
	message := &sessionsv1.Message{Id: 7, Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "read_notes", Arguments: `{"path":"notes.md"}`}}}
	published := messageEvent(sessionsserver.Labelled(lang.English(), a.tools, message))
	published.Sequence = 3
	labelOf := func(event *agentv1.WatchResponse) string {
		return event.GetMessage().GetToolCalls()[0].GetLabels()[0].GetText()
	}
	if got := labelOf(published); got != "Read notes" {
		t.Fatalf("published label = %q, want the English title", got)
	}

	reading := lang.With(t.Context(), german)
	var live []*agentv1.WatchResponse
	deliver := a.spoken(reading, func(event *agentv1.WatchResponse) error {
		live = append(live, event)
		return nil
	})
	plain := noticeEvent("a notice")
	if err := deliver(published); err != nil {
		t.Fatal(err)
	}
	if err := deliver(plain); err != nil {
		t.Fatal(err)
	}
	if got := labelOf(live[0]); got != "Notizen lesen" || live[0].GetSequence() != 3 {
		t.Errorf("live event for a German reader = label %q, sequence %d, want the German title on sequence 3", got, live[0].GetSequence())
	}
	if live[1] != plain {
		t.Error("an event without a tool call was not handed on as published")
	}
	if got := labelOf(a.wordedAll(reading, []*agentv1.WatchResponse{published})[0]); got != "Notizen lesen" {
		t.Errorf("replayed event for a German reader = label %q, want the German title", got)
	}
	if got := labelOf(published); got != "Read notes" {
		t.Errorf("the published event was changed to %q for one reader", got)
	}

	english := lang.With(t.Context(), lang.English())
	if events := []*agentv1.WatchResponse{published}; a.wordedAll(english, events)[0] != published || a.wordedAll(t.Context(), events)[0] != published {
		t.Error("a reader of English, or of no named language, was handed a copy instead of the published event")
	}
}
