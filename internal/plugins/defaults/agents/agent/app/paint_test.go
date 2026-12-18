package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// TestRunningLineDropsEscapes verifies running() strips escape sequences and control chars from MCP progress messages.
func TestRunningLineDropsEscapes(t *testing.T) {
	half := 4.0
	for _, c := range []struct {
		progress *agentv1.Progress
		want     string
	}{
		{nil, "Running..."},
		{&agentv1.Progress{Message: "reading\x1b]0;pwned\x07 the \x1b[2Jfiles\x08\r"}, "Running... · reading the files"},
		{&agentv1.Progress{Progress: 2, Total: &half, Message: " \x1b[31m\x07 "}, "Running... 50%"},
		{&agentv1.Progress{Progress: 3, Message: "step\u009b2J two"}, "Running... 3 · step two"},
	} {
		if got := running(c.progress); got != c.want {
			t.Errorf("running() = %q, want %q", got, c.want)
		}
	}
}

// unsafeDrawn lists terminal control sequences and invisible characters that must never appear in rendered output.
var unsafeDrawn = []string{"[31m", "]0;x", "\x07", "\r", "\u202e", "\U000E0041"}

// hostile wraps word in ANSI escapes, OSC titles, bidi overrides, TAG characters, and carriage returns.
func hostile(word string) string {
	return "\x1b[31m" + word + "\x1b]0;x\x07 \u202e" + word + "\U000E0041\r" + word
}

// drawnSafely asserts drawn omits unsafeDrawn sequences and preserves the visible word.
func drawnSafely(t *testing.T, site, drawn, word string) {
	t.Helper()
	for _, bad := range unsafeDrawn {
		if strings.Contains(drawn, bad) {
			t.Errorf("%s draws %q from stored text: %q", site, bad, drawn)
		}
	}
	if !strings.Contains(ansi.Strip(drawn), word) {
		t.Errorf("%s does not show %q: %q", site, word, drawn)
	}
}

// rowTexts joins drawn row strings with newlines.
func rowTexts(rows []row) string {
	texts := make([]string, len(rows))
	for i, r := range rows {
		texts[i] = r.text
	}
	return strings.Join(texts, "\n")
}

// TestStoredTextDrawsSafely verifies all rendered UI surfaces sanitize untrusted session, model, tool, and subagent strings.
func TestStoredTextDrawsSafely(t *testing.T) {
	look := theme.Blackwall()
	kit := &tui.Kit{Env: &cards.Env{Theme: look}}

	// Session names, titles, owners, folders, and projects.
	d := &desk{numbers: map[string]int{}}
	d.registry = newRegistry(d)
	d.registry.live["sub"] = &agentv1.LiveSession{SessionId: "sub", Relation: relationSubagent, Goal: hostile("goal")}
	drawnSafely(t, "sessionTitle", sessionTitle(hostile("title"), "", func() string { return "Session 1" }), "title")
	drawnSafely(t, "sessionTitle from the first message", sessionTitle("\x1b[2J", hostile("first"), func() string { return "Session 1" }), "first")
	drawnSafely(t, "nameFor", d.nameFor("sub", "\x07", ""), "goal")
	drawnSafely(t, "nameOf", d.nameOf(&agentv1.LiveSession{SessionId: "listed", Title: hostile("listed")}), "listed")
	drawnSafely(t, "a window's title", (&chat{title: hostile("window")}).Title(), "window")
	drawnSafely(t, "runBy", runBy(&sessionsv1.Owner{Process: "p", Purpose: "server", Host: hostile("host")}, "", "here"), "host")
	drawnSafely(t, "projectCell from the folder", projectCell(&sessionsv1.Session{Directory: "/work/" + hostile("folder")}, nil), "folder")
	drawnSafely(t, "projectCell from the project", projectCell(&sessionsv1.Session{}, &agentv1.LiveSession{Project: hostile("project")}),
		"project")

	// Status texts: terminal tab title, session activity, and workspace chip.
	titled := &chat{title: hostile("tab"), desk: &desk{}, log: transcript{activity: hostile("activity"),
		state: &agentv1.State{Model: hostile("model"), Project: hostile("project")}}}
	tab := titled.terminalTitle()
	for _, word := range []string{"tab", "model", "project"} {
		drawnSafely(t, "the terminal's tab title", tab, word)
	}
	drawnSafely(t, "the session's activity", titled.status(), "activity")
	drawnSafely(t, "the workspace chip", titled.SpaceLabel(), "project")

	// Transcript entries, tool calls, scanner findings, asides, and running progress.
	c := &chat{kit: kit, desk: &desk{}, markdown: render.NewMarkdown()}
	c.painted.owner, c.painted.opens = map[string]part{}, map[string]bool{}
	c.log.entries = []entry{
		{notice: hostile("notice")},
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: hostile("asked")}},
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: hostile("replied"),
			ToolCalls: []*sessionsv1.ToolCall{{Id: "call", Name: hostile("tool")}}}, answers: []int{-1}},
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: hostile("result"),
			Injections: []*sessionsv1.Injection{{From: hostile("page"), Threats: []string{hostile("threat")}}}}},
	}
	c.log.asides = []aside{{after: 4, text: hostile("aside")}}
	for i, word := range []string{"notice", "asked", "replied", "result"} {
		drawnSafely(t, "a transcript entry", rowTexts(c.draw(part{kind: partEntry, index: i}, 120)), word)
	}
	drawnSafely(t, "a tool call's head", rowTexts(c.draw(part{kind: partEntry, index: 2}, 120)), "tool")
	for _, word := range []string{"page", "threat"} {
		drawnSafely(t, "a finding of the scanner", rowTexts(c.draw(part{kind: partEntry, index: 3}, 120)), word)
	}
	drawnSafely(t, "an aside", rowTexts(c.draw(part{kind: partAside}, 120)), "aside")
	drawnSafely(t, "a running call's step", running(&agentv1.Progress{Message: hostile("step")}), "step")

	// Kept output file paths while loading and after load errors.
	unread, loading := "/work/"+hostile("kept"), "/work/"+hostile("reading")
	c.keptFiles = map[string]*keptFile{unread: {err: errors.New("open " + hostile("reason"))}, loading: {reading: true}}
	kept := (&drawer{c: c, w: 120, look: look}).kept("kept", &toolsapp.Shown{Rows: []string{"one", "two"},
		Kept: []toolsapp.KeptText{{Path: unread, From: 0, To: 1}, {Path: loading, From: 1, To: 2}}})
	for _, word := range []string{"kept", "reading"} {
		drawnSafely(t, "a kept file's path", strings.Join(kept, "\n"), word)
	}

	// Goal row, judge verdict, and goal state.
	goaled := &chat{kit: kit, log: transcript{state: &agentv1.State{Goal: &agentv1.Goal{Text: hostile("aim"), Waiting: hostile("waits")}}}}
	aimed := strings.Join(goaled.goalRow(200), "\n")
	for _, word := range []string{"aim", "waits"} {
		drawnSafely(t, "the goal row", aimed, word)
	}
	drawnSafely(t, "goalJudged", goalJudged(&agentv1.Goal{LastVerdict: "done", LastReason: hostile("judged")}), "judged")
	drawnSafely(t, "goalState", goalState(&agentv1.Goal{Waiting: hostile("waiting")}), "waiting")

	// Queue dock and queued message loaded into the composer for editing.
	queued := &chat{kit: kit, composer: cards.NewComposer(look, keys.Default(), "", nil), log: transcript{queued: &agentv1.Queue{
		Messages: []*agentv1.Pending{
			{Id: "m1", Text: hostile("queued"), State: agentv1.PendingState_PENDING_STATE_STEERING, Subagent: hostile("helper")},
			{Id: "m2", Text: "Read this", State: agentv1.PendingState_PENDING_STATE_STEERING, Reached: []string{hostile("reader")}},
		}}}}
	head, items := queued.queueDock(200)
	dock := strings.Join(append(head, items...), "\n")
	for _, word := range []string{"queued", "helper", "reader"} {
		drawnSafely(t, "the queue dock", dock, word)
	}
	if _, ok := queued.queue("edit 1"); !ok {
		t.Fatal("/queue edit 1 did not load the queued message into the composer")
	}
	drawnSafely(t, "a waiting message put back in the prompt", queued.composer.Value(), "queued")

	// Question, approval, and account limit sheets.
	q := &inquiry{chat: &chat{kit: kit}, marks: map[int]bool{}, set: &agentv1.Questions{Id: "set", From: hostile("asker"),
		Questions: []*agentv1.Question{{Id: "q1", Text: hostile("question"), Choices: []string{hostile("choice")}}, {Id: "q2", Text: "Which?"}},
		Answers:   map[string]*agentv1.Answer{"q2": {Values: []string{hostile("answer")}}}}}
	sheet := strings.Join(q.draw(200), "\n")
	for _, word := range []string{"question", "choice", "answer"} {
		drawnSafely(t, "the question sheet", sheet, word)
	}
	drawnSafely(t, "the question sheet's title", q.Title(), "asker")
	a := newApproval(&chat{kit: kit}, &agentv1.Approval{Id: "ap", Title: hostile("allow"), Command: hostile("command"),
		Reason: hostile("because"), Choices: []*agentv1.Choice{{Value: "once", Label: hostile("label")}}}, 1)
	sheet = strings.Join(a.draw(200), "\n")
	for _, word := range []string{"command", "because", "label"} {
		drawnSafely(t, "the approval sheet", sheet, word)
	}
	drawnSafely(t, "the approval sheet's title", a.Title(), "allow")
	limit := &limitSheet{chat: &chat{kit: kit}, intro: hostile("account"), acts: []loginAction{{label: hostile("switch"), does: "Use it"}},
		note: hostile("refused")}
	sheet = strings.Join(limit.draw(200, look), "\n")
	for _, word := range []string{"account", "switch", "refused"} {
		drawnSafely(t, "the account limit sheet", sheet, word)
	}

	// Subagent transcript rows, dock, detail page, and status labels.
	spawned := &chat{kit: kit, desk: &desk{}}
	spawned.spawn.apply(&agentv1.Subagent{Kind: "start", Id: "a1", Goal: hostile("goal"), Model: hostile("model")})
	spawned.spawn.apply(&agentv1.Subagent{Kind: "progress", Id: "a1", Text: hostile("note")})
	spawned.spawn.apply(&agentv1.Subagent{Kind: "start", Id: "a2", Goal: "Review"})
	spawned.spawn.apply(&agentv1.Subagent{Kind: "tool", Id: "a2", Tool: hostile("tool"), Preview: hostile("preview")})
	rows := rowTexts(spawned.spawnDrawn(spawned.spawn.live(), 200, true, true))
	_, items = spawned.agentDrawn(spawned.spawn.live(), 200, 10, false, time.Now())
	docked := strings.Join(items, "\n")
	for _, word := range []string{"goal", "model", "note", "tool", "preview"} {
		drawnSafely(t, "the subagent rows", rows, word)
		drawnSafely(t, "the subagent dock", docked, word)
	}
	page := strings.Join((&spawnScreen{chat: spawned}).detail(&spawnNode{agent: &agentv1.Subagent{Id: "a3", Goal: hostile("goal"),
		Model: hostile("model"), FilesRead: []string{hostile("path")}, Tool: hostile("tool"), Preview: hostile("preview"),
		OutputTail: []*agentv1.SubagentOutput{{Tool: hostile("ran"), Preview: hostile("output")}}, Summary: hostile("report")}}, -1), "\n")
	for _, word := range []string{"goal", "model", "path", "tool", "preview", "ran", "output", "report"} {
		drawnSafely(t, "a subagent's page", page, word)
	}
	drawnSafely(t, "statusWord", statusWord(hostile("status")), "status")

	// Completion menu offer labels.
	drawnSafely(t, "a completion's label", offerLabel(hostile("label"), "/x"), "label")

	// Delegate tool view for background and completed calls.
	for _, each := range []struct {
		result map[string]any
		words  []string
	}{
		{map[string]any{"status": "dispatched", "delegation_id": hostile("unit"), "goals": []string{hostile("aim")}, "note": hostile("note"),
			"units": []map[string]any{{"delegation_id": hostile("group"), "task_indexes": []int{0}}}}, []string{"unit", "aim", "note", "group"}},
		{map[string]any{"results": []map[string]any{{"task_index": 0, "status": "completed", "summary": hostile("report"),
			"model": hostile("model")}}}, []string{"report", "model"}},
	} {
		result, err := json.Marshal(each.result)
		if err != nil {
			t.Fatal(err)
		}
		shown := delegateResult(toolsapp.Call{Result: string(result)}, 80, look)
		if shown == nil {
			t.Fatalf("delegateResult() returned nil for %s", result)
		}
		view := strings.Join(append([]string{shown.Head}, shown.Rows...), "\n")
		for _, word := range each.words {
			drawnSafely(t, "the delegate view", view, word)
		}
	}
}

// TestPaddingFollowsTheLayout verifies indent and apart hold as many spaces as the layout constants they stand for.
func TestPaddingFollowsTheLayout(t *testing.T) {
	if want := strings.Repeat(" ", space.Lead); indent != want {
		t.Errorf("indent = %q, want space.Lead spaces %q", indent, want)
	}
	if want := strings.Repeat(" ", render.ColumnGap); apart != want {
		t.Errorf("apart = %q, want render.ColumnGap spaces %q", apart, want)
	}
}

// TestSubagentsRankActiveAndFailedFirst verifies the status sort order, with unknown statuses last.
func TestSubagentsRankActiveAndFailedFirst(t *testing.T) {
	want := map[string]int{"running": 0, "queued": 1, "failed": 2, "error": 2, subagentWaiting: 2, "timeout": 3, "interrupted": 3,
		"completed": 4}
	for _, status := range subagentStatuses {
		if got := rankOf(status); got != want[status] {
			t.Errorf("rankOf(%q) = %d, want %d", status, got, want[status])
		}
	}
	for _, status := range []string{"", "paused", "Running"} {
		if got := rankOf(status); got != 5 {
			t.Errorf("rankOf(%q) = %d, want 5", status, got)
		}
	}
}

// TestBusyLabelsNameEachEnterMode verifies each Enter behavior mode has its status label and an unknown mode gets an empty label.
func TestBusyLabelsNameEachEnterMode(t *testing.T) {
	for mode, want := range map[string]string{agentconfig.BusyQueue: "enter sends it after this reply",
		agentconfig.BusySteer: "enter adds it to this reply", agentconfig.BusyInterrupt: "enter interrupts the reply with it", "": "",
		"wait": ""} {
		if got := whileBusy(mode); got != want {
			t.Errorf("whileBusy(%q) = %q, want %q", mode, got, want)
		}
	}
}

// TestLeaderActionsAreUnique verifies each leader-key action in the session window has its own ID.
func TestLeaderActionsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, action := range leading() {
		if seen[action.ID] {
			t.Errorf("leader action %q is listed twice", action.ID)
		}
		seen[action.ID] = true
	}
	if !seen[agentsAction] || !seen[queueDropAction] || len(seen) != 13 {
		t.Errorf("leader actions = %v, want 13 including %q and %q", seen, agentsAction, queueDropAction)
	}
}

// TestReferencesQuoteWhatWouldReadAsSyntax verifies line suffixes, spaces, and trailing punctuation get quoted, open quotes are
// recognized, and entry names stay lowercase words.
func TestReferencesQuoteWhatWouldReadAsSyntax(t *testing.T) {
	for path, want := range map[string]string{"src/a.go": "@file:src/a.go", "src/a.go:12": "@file:`src/a.go:12`",
		"src/a.go:3-9": "@file:`src/a.go:3-9`", "my notes.md": "@file:`my notes.md`", "end.": "@file:`end.`", "a:b": "@file:a:b"} {
		if got := referenceTo(path, false); got != want {
			t.Errorf("referenceTo(%q) = %q, want %q", path, got, want)
		}
	}
	for word, want := range map[string]bool{"@file:`my no": true, `@folder:"a b`: true, "@file:'x": true, "@file:my no": false,
		"@file:`done` x": false} {
		if got := openQuote().MatchString(word); got != want {
			t.Errorf("openQuote matches %q = %v, want %v", word, got, want)
		}
	}
	for typed, refused := range map[string]bool{"work": false, " Work_2 ": false, "-x": true, "a b": true, "": false} {
		if got := nameRefused(typed, "entry", nil) != ""; got != refused {
			t.Errorf("nameRefused(%q) refused = %v, want %v", typed, got, refused)
		}
	}
	if got := nameRefused("work", "entry", map[string]any{"work": true}); got != "There is already an entry named work." {
		t.Errorf("nameRefused for a taken name = %q", got)
	}
}
