package promise

import (
	"strings"
	"testing"
)

// Test case for acknowledgment detection.
type ackCase struct {
	reply, asked string
	results      int
	workspace    bool
	agents       []string
	want         bool
}

func TestAck(t *testing.T) {
	const (
		reproAsked = "check the current status of the server, grab the latest error logs, and let me know if there's anything critical"
		reproAck   = "I will start by running a health check command on the server to see its current status."
		codeAsked  = "review the codebase in /app"
		codeAck    = "Let me inspect the repository files first."
	)
	cases := []ackCase{
		// Workspace announcements trigger a nudge on Codex, while final reports do not.
		{reply: "Creating the migration file in the repo now.", asked: "add a migration", workspace: true, want: true},
		{reply: "Testing complete. The repo is clean.", asked: "add a migration", workspace: true, want: false},
		// Text prompt alongside an image references the workspace.
		{reply: codeAck, asked: codeAsked, workspace: true, want: true},
		// Enabled for all models, with no workspace reference required.
		{reply: reproAck, asked: reproAsked, want: true},
		// A prior tool result disqualifies the reply as an unfulfilled acknowledgment.
		{reply: codeAck, asked: codeAsked, results: 1, want: false},
		{reply: reproAck, asked: reproAsked, results: 2, want: false},
		// Replies asking the user a question wait for an answer.
		{reply: "Let me know if you want me to check the repo?", asked: reproAsked, want: false},
		{reply: "I'll check the logs. Which environment do you mean?", asked: reproAsked, want: false},
		{reply: "Let me check the logs (is it the staging server?) and report back.", asked: reproAsked, want: false},
		// Replies exceeding ackLongest are not treated as acknowledgments.
		{reply: "Let me check the logs. " + strings.Repeat("Details follow. ", 80), asked: reproAsked, want: false},
		{reply: "", asked: reproAsked, want: false},
	}
	// Immediate action announcements trigger a nudge when enabled for all models.
	agent := []string{"acme-acp", "copilot"}
	for _, reply := range []string{
		"Launching it now.",
		"Launching it on Copilot via acpx.",
		"Writing the task brief, then launching it on Copilot via acpx.",
		"Brief written. Creating the session now.",
		"Brief written. Creating the session on Copilot.",
		"EXIT=1 \u2014 checking the actual log.",
		"Exited \u2014 checking the actual log.",
		"Relaunching with corrected arguments.",
		"Relaunching with globals before the agent name.",
		"Running now (pid 19441, no early exit). Checking the log\u2026",
		"Brief written\nCreating the session now",
		"Checking whether the service is healthy.",
		"Launching now \u2014 see https://ci.example.com/run?id=5 for progress.",
		"Creating the session now. Then launching the worker.",
		"Checking the log now. Will report back.",
		"Exit code 1. Checking the actual log.",
		"Step 2. Creating the session now.",
		"Attempt 2. Relaunching with corrected arguments.",
		"Exit code 1. Attempt 2. Relaunching with corrected arguments.",
		"Exit code 1. Step 2. Checking the actual log.",
		"Attempt 1. Attempt 2. Relaunching with corrected arguments.",
	} {
		cases = append(cases, ackCase{reply: reply, asked: "write the brief and launch the session", agents: agent, want: true})
	}
	// Questions, completion reports, advice, and option lists never trigger a nudge.
	for _, reply := range []string{
		"Should I launch it now?",
		"Nothing to do here.",
		"Interesting result, and no action is needed.",
		"Done. The deployment succeeded.",
		"Testing completed successfully.",
		"Checking finished with no issues.",
		"Testing has completed successfully.",
		"Checking is complete.",
		"Running was successful.",
		"Testing complete.",
		"Checking done.",
		"Running successful.",
		"Testing the parser completed successfully.",
		"Checking the logs finished with no errors.",
		"Testing completed in 3.2 seconds.",
		"Checking finished at 10:42.",
		"Running the suite passed 42 of 42 assertions.",
		"Testing completed and everything looks good.",
		"Running the suite passed. 42 tests, 0 failures.",
		"Running the suite in parallel with pytest-xdist is the fastest win.",
		"Checking the CI logs would be the first step.",
		"Reading the traceback tells you which parser rule failed.",
		"Reading the traceback gives you the failing rule.",
		"Running the suite locally reproduces the failure.",
		"Checking the CI logs seems like the first step.",
		"Running the suite locally reproduced the failure.",
		"Checking the CI logs revealed a stale cache.",
		"Testing the parser found three bugs.",
		"Reviewing the diff surfaced two issues.",
		"Running the tests fails intermittently.",
		"Running the suite that ships with the repo reproduces the failure.",
		"Reading the traceback that pytest prints gives the failing rule.",
		"Testing the branch that CI builds found three bugs.",
		"Reading the traceback explains the failure.",
		"Checking the logs confirms the theory.",
		"Running the migration breaks the schema.",
		"Testing the parser produces a stack trace.",
		"Creating the migration that adds the users table.",
		"Checking the job that failed in CI.",
		"Running the migration via script improves speed.",
		"Running now \u2014 this improves reliability.",
		"Checking the actual log reveals the cause.",
		"Relaunching with corrected arguments improves reliability.",
		"Checking whether the service is healthy improves reliability.",
		"Then launching the worker improves reliability.",
		"Running the suite now. 42 passed, 0 failed.",
		"Checking the log now. Testing completed successfully.",
		"Checking the actual log. The job failed because the token expired.",
		"Running the suite locally works now.",
		"Creating the index speeds queries now.",
		"Running the suite works on Copilot.",
		"Testing happens via acpx.",
		"Checking the actual log. The error was a missing token.",
		"Checking the log now. The build is green.",
		"Launching it now. The deployment is live.",
		"Reviewing the diff. Everything looks fine.",
		"Testing the parser.\n\nAll 42 tests pass.",
		"Running the numbers. The total is 42.",
		"A few options:\n- Running the suite with a fixed seed\n- Pinning the dependency.",
		"Two ideas:\n* Checking the CI cache\n* Bumping the timeout.",
		"Options:\n1. Running the suite locally.",
		"Two options. 1. Running the suite locally. 2. Pinning the dependency.",
		"Two options. 1. Pinning the dependency. 2. Running the suite locally.",
		"Two options. 1. Checking the actual log. 2. Bumping the timeout.",
		"Two options. 1. Relaunching with corrected arguments. 2. Pinning the dep.",
		"Two approaches. 1. Checking the actual log. 2. Bumping the timeout.",
		"Two approaches. 1. Pinning the dependency. 2. Checking the actual log.",
		"Two ways. 1. Creating the session now. 2. Pinning the dep.",
		"Two options. Step 1. Pinning the dependency. Step 2. Relaunching with corrected arguments.",
		"Step 1. Pinning the dependency. Step 2. Relaunching with corrected arguments.",
		"Step 1. Pinning the dependency. Step 3. Relaunching with corrected arguments.",
		"Two options. 2. Pinning the dependency. 3. Checking the actual log.",
		"Possible fixes. 1. Checking the actual log. 2. Bumping the timeout.",
		"Two options: pinning the dep, checking the actual log.",
		"Two fixes: bumping the timeout, relaunching with corrected arguments.",
		"Option: 1. Launching it now.",
		"Options: 1. Creating the session now.",
	} {
		cases = append(cases, ackCase{reply: reply, asked: "launch the session", agents: agent, want: false})
	}
	// Launches only match configured provider agents by name, alias, or binary, not unrelated providers or words.
	named := []string{"acme-acp", "acme", "acmecli"}
	for reply, want := range map[string]bool{
		"Launching it on acme-acp via acpx.":    true,
		"Relaunching the session on acme.":      true,
		"Launching it on acmecli via acpx.":     true,
		"Starting the job on monday.":           false,
		"Launching it on OpenRouter.":           false,
		"Relaunching the session on plain-key.": false,
	} {
		cases = append(cases, ackCase{reply: reply, asked: "go", agents: named, want: want})
	}
	// Without configured provider agents, agent-targeted launches do not match.
	cases = append(cases, ackCase{reply: "Launching it on acme-acp via acpx.", asked: "go", want: false})
	// An agent name holding a rune that is not printable, here U+061C, still compiles and matches as written.
	marked := "acme" + string(rune(0x061c))
	cases = append(cases, ackCase{reply: "Launching it on " + marked + " via acpx.", asked: "go", agents: []string{marked}, want: true})
	// A promise written with a curly apostrophe reads like one with a straight apostrophe.
	cases = append(cases, ackCase{reply: "I’ll check the repo files.", asked: reproAsked, want: true})
	for _, c := range cases {
		if got := Ack(c.reply, c.asked, c.results, c.workspace, c.agents); got != c.want {
			t.Errorf("Ack(%q, asked %q, %d results, workspace %v) = %v, want %v", c.reply, c.asked, c.results, c.workspace, got, c.want)
		}
	}
}

func TestFragment(t *testing.T) {
	const english = "Build the workbook and report back."
	// Collapsed fragments in an English conversation.
	for _, reply := range []string{"пар", "?warming up", ",and", "ошибка", "!warming"} {
		if !Fragment(reply, english) {
			t.Errorf("Fragment(%q) = false, want true", reply)
		}
	}
	// Valid terse answers.
	for _, reply := range []string{
		"42", "SQLite", "report.csv", "3.14159", "€12.50", "你好。", "Done.", "True", "a51143fbbe",
		"2026-09-19", "/tmp/out.log", "$5", "#123", "-1", "(a)", ".env", "~/x", "+1", "✅",
		":8080", "::1", ":)", ";;", ":=", "}", "N/A", "**Done**", "`ok`", "{}", "null",
		"Reading is a skill", "The answer is 43.", strings.Repeat("x", 25), "",
	} {
		if Fragment(reply, english) {
			t.Errorf("Fragment(%q) = true, want false", reply)
		}
	}
	// Valid terse answers in the same script as the user prompt.
	for _, c := range []struct{ asked, reply string }{
		{"把工作簿建好然后告诉我", "是"}, {"把工作簿建好然后告诉我", "已完成"},
		{"Собери таблицу и отчитайся", "Готово"}, {"Собери таблицу и отчитайся", "да"},
		{"ワークブックを作って報告して", "はい"}, {"أنشئ المصنف ثم أخبرني", "تم"},
		{"Собери таблицу", "нет"},
	} {
		if Fragment(c.reply, c.asked) {
			t.Errorf("Fragment(%q, %q) = true, want false", c.reply, c.asked)
		}
	}
}

func TestTrailing(t *testing.T) {
	for _, reply := range []string{
		"Found the config file. Let me now update it.",
		"The tests pass. I will now push the branch.",
		"Good. I'll now run the linter",
		"Good. I’ll now run the linter",
		"Done with step one. Next, I check the logs",
		"Step one complete. Next: I run the tests",
	} {
		if !Trailing(reply) {
			t.Errorf("Trailing(%q) = false, want true", reply)
		}
	}
	for _, reply := range []string{
		// Announcement followed by substantive content.
		"I will now explain the tradeoffs. First, caching: the design keeps the prefix stable. Second, alternation: roles must strictly alternate.",
		// Long substantive reply.
		strings.Repeat("Here is the full analysis. ", 30) + "Let me now summarize.",
		// Plain final answers.
		"The answer is 42.", "All tests pass and the branch is pushed.", "",
		// Offers to the user.
		"I can help with that tomorrow if you'd like.", "If you want, I will happily review the PR once CI is green. Just say so!",
		// Reasoning plans are not trailing announcements.
		"Let me batch the terminal calls and run them in parallel.",
		"...Let me load the doctrine skill first, then run checks.",
		"Initial hypothesis: the config is stale. I need to check the log.",
		"I'm going to run the tests now",
		"嗯，长度合适。Let me check the file first.",
	} {
		if Trailing(reply) {
			t.Errorf("Trailing(%q) = true, want false", reply)
		}
	}
}

func TestPlanned(t *testing.T) {
	for _, reasoning := range []string{
		"Let me batch the terminal calls and run them in parallel.",
		"...Let me load the doctrine skill first, then run checks.",
		"Initial hypothesis: the config is stale. I need to check the log.",
		"I'm going to run the tests now",
		"Let’s batch the terminal calls.",
		"嗯，长度合适。Let me check the file first.",
		strings.Repeat("Thinking about the task. ", 60) + "Let me read the file.",
		"พร้อมแล้ว \u2014 จะให้ผมส่ง JANUS...",
		"ผมจะตรวจโค้ดให้เดี๋ยวนี้เลยครับ",
		"เข้าใจแล้ว. ต่อไปจะลองรันเทสต์ดูครับ",
		"คิดอยู่\u2026 ขอเริ่มจากไฟล์แรกก่อนนะครับ",
		"บั๊กอยู่ตรงนี้\nจะแก้ให้เลยครับ",
	} {
		if !Planned(reasoning) {
			t.Errorf("Planned(%q) = false, want true", reasoning)
		}
	}
	for _, reasoning := range []string{
		"The answer is 42.",
		"Let me check the arithmetic. 6 times 7 is 42, so the answer is 42.",
		"If you want, I will happily review the PR once CI is green. Just say so!",
		"structured reasoning answer",
		"",
		"คำตอบคือ 42 ครับ",
		"ตรวจสอบแล้ว. คำตอบคือ 42 ครับ",
		"พรุ่งนี้จะฝนตกทั่วประเทศ",
	} {
		if Planned(reasoning) {
			t.Errorf("Planned(%q) = true, want false", reasoning)
		}
	}
}

func TestModeOf(t *testing.T) {
	for _, c := range []struct {
		setting any
		codex   bool
		want    Mode
	}{
		{true, false, All}, {"Always", false, All}, {false, true, Off}, {"never", true, Off},
		{[]any{"Vendor/Model-A"}, false, All}, {[]any{"model-b"}, false, Off}, {[]string{"vendor/model-a"}, true, All}, {[]any{" "}, true, Off},
		{[]string{"model-a"}, true, Off}, {[]any{" vendor/model-a "}, false, All},
		{"auto", true, Workspace}, {nil, false, Off}, {"weird", true, Workspace}, {"auto", false, Off},
		{true, true, All}, {"true", false, All}, {"yes", false, All}, {"on", false, All}, {"ON", false, All},
		{nil, true, Workspace}, {"off", true, Off}, {"no", false, Off}, {"false", true, Off},
	} {
		if got := ModeOf(c.setting, "vendor/model-a", c.codex); got != c.want {
			t.Errorf("ModeOf(%v, codex %v) = %v, want %v", c.setting, c.codex, got, c.want)
		}
	}
}
