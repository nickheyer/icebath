package app

import (
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func TestSpawnHUDLimitsAndActiveWidths(t *testing.T) {
	tests := []struct {
		name   string
		agents []*agentv1.Subagent
		limits *agentv1.SubagentsResponse
		want   string
	}{
		{
			name: "default leaf-only depth 1 with 2 of 3 active is not at limit",
			agents: []*agentv1.Subagent{
				{Id: "a1", Status: "running", Depth: 0},
				{Id: "a2", Status: "running", Depth: 0},
			},
			limits: &agentv1.SubagentsResponse{MaxSpawnDepth: 1, MaxConcurrentChildren: 3},
			want:   "subagents 2 of 3 at once",
		},
		{
			name: "default leaf-only depth 1 at concurrency cap flags at the limit",
			agents: []*agentv1.Subagent{
				{Id: "a1", Status: "running", Depth: 0},
				{Id: "a2", Status: "running", Depth: 0},
				{Id: "a3", Status: "running", Depth: 0},
			},
			limits: &agentv1.SubagentsResponse{MaxSpawnDepth: 1, MaxConcurrentChildren: 3},
			want:   "at the limit: subagents 3 of 3 at once",
		},
		{
			name: "completed subagents do not inflate active concurrency",
			agents: []*agentv1.Subagent{
				{Id: "a1", Status: "completed", Depth: 0},
				{Id: "a2", Status: "completed", Depth: 0},
				{Id: "a3", Status: "running", Depth: 0},
			},
			limits: &agentv1.SubagentsResponse{MaxSpawnDepth: 1, MaxConcurrentChildren: 3},
			want:   "subagents 1 of 3 at once",
		},
		{
			name: "nested depth allowed and not yet reached",
			agents: []*agentv1.Subagent{
				{Id: "a1", Status: "running", Depth: 0},
				{Id: "a2", Status: "running", Depth: 0},
			},
			limits: &agentv1.SubagentsResponse{MaxSpawnDepth: 2, MaxConcurrentChildren: 3},
			want:   "subagents 1 of 2 deep, 2 of 3 at once",
		},
		{
			name: "nested depth cap reached flags at the limit",
			agents: []*agentv1.Subagent{
				{Id: "a1", Status: "running", Depth: 0},
				{Id: "a2", ParentId: "a1", Status: "running", Depth: 1},
			},
			limits: &agentv1.SubagentsResponse{MaxSpawnDepth: 2, MaxConcurrentChildren: 3},
			want:   "at the limit: subagents 2 of 2 deep, 1 of 3 at once, 1 more working",
		},
		{
			name:   "paused with no subagents",
			limits: &agentv1.SubagentsResponse{Paused: true},
			want:   "new subagents held back",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := spawnHUD(tc.agents, tc.limits); got != tc.want {
				t.Errorf("spawnHUD() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSpawnStateKeepsBackgroundSubagentsLiveAcrossTurnEnd(t *testing.T) {
	var s spawnState
	s.apply(&agentv1.Subagent{Kind: "start", Id: "a1", Goal: "Review auth", Model: "gpt-6.2-sol"})
	s.apply(&agentv1.Subagent{Kind: "start", Id: "a2", Goal: "Review UI", Model: "gpt-6.2-sol"})

	// Parent turn ends while both subagents are still working in the background.
	if tree := s.finish("sess-1"); tree != nil {
		t.Fatalf("finish() archived tree while subagents were still in flight: %+v", tree)
	}
	if !s.closing || len(s.agents) != 2 {
		t.Fatalf("expected closing=true and 2 live agents, got closing=%v len=%d", s.closing, len(s.agents))
	}

	// Subsequent progress and tool events keep updating live state; newer tool supersedes older progress note.
	s.apply(&agentv1.Subagent{Kind: "progress", Id: "a1", Text: "[1/2] Read (5)", ToolCount: 5})
	s.apply(&agentv1.Subagent{Kind: "tool", Id: "a1", Tool: "Search", Preview: "auth.go", ToolCount: 6})
	if got := s.latest("a1"); got != "Search   auth.go" {
		t.Errorf("latest(a1) = %q, want %q", got, "Search   auth.go")
	}
	if live := s.live(); len(live) != 2 || live[0].GetToolCount() != 6 {
		t.Errorf("live agents did not retain ToolCount=6: %+v", live)
	}

	// Completing one subagent still keeps both until the second finishes.
	s.apply(&agentv1.Subagent{Kind: "complete", Id: "a1", Status: "completed", ToolCount: 6})
	if tree := s.maybeFinish("sess-1"); tree != nil {
		t.Fatalf("maybeFinish() archived before all background subagents finished")
	}

	// Completing the last subagent archives the tree for /replay.
	s.apply(&agentv1.Subagent{Kind: "complete", Id: "a2", Status: "completed", ToolCount: 4})
	tree := s.maybeFinish("sess-1")
	if tree == nil {
		t.Fatal("maybeFinish() did not archive tree once all background subagents completed")
	}
	if len(s.agents) != 0 || s.closing || len(s.trees) != 1 || len(tree.GetSubagents()) != 2 {
		t.Errorf("unexpected state after archive: agents=%d closing=%v trees=%d subagents=%d",
			len(s.agents), s.closing, len(s.trees), len(tree.GetSubagents()))
	}
}

func TestSpawnDrawnShowsToolCountAndFallbackActivityStep(t *testing.T) {
	c := &chat{
		kit:  &tui.Kit{Env: &cards.Env{Theme: theme.Blackwall()}},
		desk: &desk{},
	}
	c.spawn.apply(&agentv1.Subagent{Kind: "start", Id: "a1", Goal: "Review auth", Model: "gpt-6.2-sol"})
	c.spawn.apply(&agentv1.Subagent{Kind: "tool", Id: "a1", Tool: "Read", Preview: "auth.go", ToolCount: 3})

	// Second agent simulates a registry fallback subagent without live spawn.agents entry.
	agents := append(c.spawn.live(), &agentv1.Subagent{
		Id:     "a2",
		Goal:   "Review UI",
		Model:  "gpt-6.2-sol",
		Status: "running",
		Tool:   "running Search",
	})
	rows := c.spawnDrawn(agents, 120, true, true)
	var plain []string
	for _, r := range rows {
		plain = append(plain, ansi.Strip(r.text))
	}
	joined := strings.Join(plain, "\n")
	for _, want := range []string{"3 tool calls", "↳ Read auth.go", "↳ running Search"} {
		if !strings.Contains(joined, want) {
			t.Errorf("spawnDrawn output missing %q:\n%s", want, joined)
		}
	}
}

func TestChatTitlesOffersShortFormForLongTitles(t *testing.T) {
	c := &chat{title: "Hey can you review currently staged changes, feel free to spin up a subagent or two"}
	forms := c.Titles()
	if len(forms) != 2 {
		t.Fatalf("Titles() = %q, want 2 forms", forms)
	}
	if forms[0] != c.title {
		t.Errorf("forms[0] = %q, want full title %q", forms[0], c.title)
	}
	if ansi.StringWidth(forms[1]) > nameWidth {
		t.Errorf("forms[1] = %q exceeds nameWidth %d", forms[1], nameWidth)
	}

	short := &chat{title: "Short title"}
	if got := short.Titles(); len(got) != 1 || got[0] != "Short title" {
		t.Errorf("short chat Titles() = %q, want single form", got)
	}
}

func TestHeldByAnotherLiveProcessAllowsRelaunchAndBlocksConcurrentLive(t *testing.T) {
	d := &desk{processID: "999999-new", host: "host-a"}

	// Exited process (non-existent PID): normal quit-and-relaunch must reopen.
	if d.heldByAnotherLiveProcess(chatState{Session: "s1", Process: "2147483000-old", PID: 2147483000, Host: "host-a"}) {
		t.Error("saved card from exited process should not be treated as held by another live process")
	}

	// Legacy layout without Process field must reopen.
	if d.heldByAnotherLiveProcess(chatState{Session: "s1"}) {
		t.Error("legacy saved card without Process should reopen")
	}

	// Another live process on the same host (parent PID of test runner) must be skipped.
	ppid := os.Getppid()
	if ppid > 0 && ppid != os.Getpid() && proc.Running(ppid) {
		pstart, _ := proc.StartTime(ppid)
		if !d.heldByAnotherLiveProcess(chatState{Session: "s1", Process: "other-live", PID: ppid, Start: pstart, Host: "host-a"}) {
			t.Errorf("saved card from live peer process (ppid=%d) should be skipped", ppid)
		}
		// Mismatched start time (PID reuse after restart) must reopen.
		if pstart > 1000 && d.heldByAnotherLiveProcess(chatState{Session: "s1", Process: "other-old", PID: ppid, Start: pstart - 10000, Host: "host-a"}) {
			t.Error("saved card with mismatched start time (PID reuse) should reopen")
		}
	}
}
