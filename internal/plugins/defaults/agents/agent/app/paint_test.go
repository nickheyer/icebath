package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// TestRunningLineDropsEscapes checks the line for a running call: the step a tool reports, which an MCP server can send, comes without
// escape sequences or control characters, and the line has no step when the step is blank after that.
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
			t.Errorf("the running line is %q, want %q", got, c.want)
		}
	}
}

// unsafeDrawn is what stored text must never bring to the screen: an SGR sequence and a window title change, or what is left of them
// once a terminal took the escape, the bell that ends the title change, a carriage return, a right to left override and a hidden TAG
// character. The theme paints in full colour, so no drawing of its own holds any of these.
var unsafeDrawn = []string{"[31m", "]0;x", "\x07", "\r", "\u202e", "\U000E0041"}

// hostile returns text the way a store, a model or a tool can hand it over: the word three times among an SGR sequence, a window title
// change, a right to left override, a TAG character and a carriage return.
func hostile(word string) string {
	return "\x1b[31m" + word + "\x1b]0;x\x07 \u202e" + word + "\U000E0041\r" + word
}

// drawnSafely fails the test when what a site drew holds anything in unsafeDrawn, or does not show the word the site was given.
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

// rowTexts returns the text of drawn rows, one row a line.
func rowTexts(rows []row) string {
	texts := make([]string, len(rows))
	for i, r := range rows {
		texts[i] = r.text
	}
	return strings.Join(texts, "\n")
}

// TestStoredTextDrawsSafely gives every kind of place in the agent screens that draws stored session, model, tool or subagent text a
// text with an escape sequence, a window title change, a carriage return, a right to left override and a TAG character. It draws each
// place and checks that none of them reaches the drawing while the words around them still show: session names, the status texts, the
// transcript, a kept file's path, the goal row, the queue dock and a waiting message put back in the prompt, the question, approval and
// account limit sheets, the subagent rows, dock and page, the completion menu and the delegate view.
func TestStoredTextDrawsSafely(t *testing.T) {
	look := theme.Blackwall()
	kit := &tui.Kit{Env: &cards.Env{Theme: look}}

	// Session names: a title, a first message, a subagent's goal, a listed session's title, a window's title, the computer that runs a
	// session, a folder and a project
	d := &desk{numbers: map[string]int{}}
	d.registry = newRegistry(d)
	d.registry.live["sub"] = &agentv1.LiveSession{SessionId: "sub", Relation: relationSubagent, Goal: hostile("goal")}
	drawnSafely(t, "sessionTitle", sessionTitle(hostile("title"), "", 1), "title")
	drawnSafely(t, "sessionTitle from the first message", sessionTitle("\x1b[2J", hostile("first"), 1), "first")
	drawnSafely(t, "nameFor", d.nameFor("sub", "\x07", ""), "goal")
	drawnSafely(t, "nameOf", d.nameOf(&agentv1.LiveSession{SessionId: "listed", Title: hostile("listed")}), "listed")
	drawnSafely(t, "a window's title", (&chat{title: hostile("window")}).Title(), "window")
	drawnSafely(t, "runBy", runBy(&sessionsv1.Owner{Process: "p", Purpose: "server", Host: hostile("host")}, "", "here"), "host")
	drawnSafely(t, "projectCell from the folder", projectCell(&sessionsv1.Session{Directory: "/work/" + hostile("folder")}, nil), "folder")
	drawnSafely(t, "projectCell from the project", projectCell(&sessionsv1.Session{}, &agentv1.LiveSession{Project: hostile("project")}),
		"project")

	// The status texts: the terminal's tab title with the model and the project, the session's activity and the workspace chip
	titled := &chat{title: hostile("tab"), desk: &desk{}, log: transcript{activity: hostile("activity"),
		state: &agentv1.State{Model: hostile("model"), Project: hostile("project")}}}
	tab := titled.terminalTitle()
	for _, word := range []string{"tab", "model", "project"} {
		drawnSafely(t, "the terminal's tab title", tab, word)
	}
	drawnSafely(t, "the session's activity", titled.status(), "activity")
	drawnSafely(t, "the workspace chip", titled.SpaceLabel(), "project")

	// The transcript: a notice, a message the user sent, a reply with a tool call, the call's result with a finding of the scanner, an
	// aside and a running call's step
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

	// The path of a file that keeps a tool's full output comes from the stored result, while it is read and once it could not be read
	unread, loading := "/work/"+hostile("kept"), "/work/"+hostile("reading")
	c.keptFiles = map[string]*keptFile{unread: {err: errors.New("open " + hostile("reason"))}, loading: {reading: true}}
	kept := (&drawer{c: c, w: 120, look: look}).kept("kept", &toolsapp.Shown{Rows: []string{"one", "two"},
		Kept: []toolsapp.KeptText{{Path: unread, From: 0, To: 1}, {Path: loading, From: 1, To: 2}}})
	for _, word := range []string{"kept", "reading"} {
		drawnSafely(t, "a kept file's path", strings.Join(kept, "\n"), word)
	}

	// The goal row above the prompt, what the judge said and the goal's state
	goaled := &chat{kit: kit, log: transcript{state: &agentv1.State{Goal: &agentv1.Goal{Text: hostile("aim"), Waiting: hostile("waits")}}}}
	aimed := strings.Join(goaled.goalRow(200), "\n")
	for _, word := range []string{"aim", "waits"} {
		drawnSafely(t, "the goal row", aimed, word)
	}
	drawnSafely(t, "goalJudged", goalJudged(&agentv1.Goal{LastVerdict: "done", LastReason: hostile("judged")}), "judged")
	drawnSafely(t, "goalState", goalState(&agentv1.Goal{Waiting: hostile("waiting")}), "waiting")

	// The queue dock with the subagents that read a steer, and a waiting message put back in the prompt to change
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
		t.Fatal("/queue edit 1 did not put the waiting message in the prompt")
	}
	drawnSafely(t, "a waiting message put back in the prompt", queued.composer.Value(), "queued")

	// The question sheet with an answer given, the approval sheet and the account limit sheet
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

	// The subagent rows in the transcript and in the dock: a goal, a model, a note and a tool step with its preview, then a subagent's
	// page with the files it read, its output and its report, and a status of another kind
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

	// The completion menu's label for an offer
	drawnSafely(t, "a completion's label", offerLabel(hostile("label"), "/x"), "label")

	// The delegate view of a call sent to the background and of a call that finished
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
			t.Fatalf("the delegate view shows nothing for %s", result)
		}
		view := strings.Join(append([]string{shown.Head}, shown.Rows...), "\n")
		for _, word := range each.words {
			drawnSafely(t, "the delegate view", view, word)
		}
	}
}
