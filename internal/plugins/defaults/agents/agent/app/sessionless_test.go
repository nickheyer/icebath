package app

import (
	"context"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// commandClient records the commands and size reports a chat window sends.
type commandClient struct {
	agentv1connect.AgentServiceClient
	mu       sync.Mutex
	commands []*agentv1.CommandRequest
	resizes  []*agentv1.ResizeRequest
}

func (r *commandClient) Command(_ context.Context, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, request)
	return &agentv1.CommandResponse{Outcome: "ran", Output: "icebath 3"}, nil
}

func (r *commandClient) Resize(_ context.Context, request *agentv1.ResizeRequest) (*agentv1.ResizeResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resizes = append(r.resizes, request)
	return &agentv1.ResizeResponse{}, nil
}

// A window with no session yet runs a command the server says needs no session without starting one, and starts a session for every
// other command, whatever this app's own table of commands says of it: /model with an argument is a command of this app's table that
// the app hands to the server, and the server runs it only in a session.
func TestAnEmptyWindowStartsASessionForACommandThatNeedsOne(t *testing.T) {
	d, _, _ := testDesk(t, t.Context(), t.TempDir())
	agents := &commandClient{}
	d.agents = agents
	c := d.start(nil, "default")
	c.commands = []*slashv1.Command{{Name: "model", NeedsSession: true}, {Name: "version", Aliases: []string{"v"}}}

	if cmd := c.send("/model vendor/model-a"); cmd != nil && !c.starting {
		t.Fatal("/model vendor/model-a in a window with no session did not start a session, so the server refuses it for want of one")
	}
	c.starting, c.waiting = false, nil
	c.errands = nil

	cmd := c.send("/v")
	if c.starting {
		t.Fatal("/v, which the server runs without a session, started a session")
	}
	if cmd == nil {
		t.Fatal("/v was not run")
	}
	cmd()
	agents.mu.Lock()
	if len(agents.commands) != 1 || agents.commands[0].GetLine() != "/v" || agents.commands[0].GetSessionId() != "" {
		agents.mu.Unlock()
		t.Fatalf("commands sent = %v, want /v run without a session", agents.commands)
	}
	agents.mu.Unlock()

	// The server finds the command a line names in other letter case, and with "_" for "-", so the window decides by the same rule:
	// such a line runs without a session as the server would run it, and a session is started for one that needs it.
	c.commands = append(c.commands, &slashv1.Command{Name: "tool-list"}, &slashv1.Command{Name: "compact-now", NeedsSession: true})
	for _, line := range []string{"/VERSION", "/V", "/tool_list"} {
		cmd := c.send(line)
		if c.starting || cmd == nil {
			t.Fatalf("%s, which the server runs without a session, started a session (starting=%v) or was not run", line, c.starting)
		}
		cmd()
	}
	if cmd := c.send("/Compact_Now"); cmd != nil && !c.starting {
		t.Fatal("/Compact_Now, which the server runs only in a session, did not start one")
	}
	agents.mu.Lock()
	defer agents.mu.Unlock()
	if len(agents.commands) != 4 {
		t.Fatalf("commands sent = %v, want /v, /VERSION, /V and /tool_list run without a session", agents.commands)
	}
}

// A window that closed reports no size: a report the close cancelled, or one a callback queued before the close asked for, is not
// sent afterwards for a window that is gone.
func TestAClosedWindowReportsNoSize(t *testing.T) {
	d, _, _ := testDesk(t, t.Context(), t.TempDir())
	agents := &commandClient{}
	d.agents = agents
	c := d.start(&sessionsv1.Session{Id: "s1", Profile: "default"}, "default")
	c.log.state = &agentv1.State{Mine: true, Holder: "w1"}
	// The window laid out a size the server does not have yet.
	c.size.wide, c.size.tall = 100, 30
	if !c.unreported() {
		t.Fatal("the window should owe the server its size before it closes")
	}
	c.Update(wm.ClosedMsg{})
	// A stream batch, or the ask View made, reaches the loop after the close.
	runAll(c.intake(c.epoch-1, &inbox{}))
	runAll(c.resize())
	agents.mu.Lock()
	defer agents.mu.Unlock()
	if len(agents.resizes) != 0 {
		t.Fatalf("a closed window reported its size %d times: %v", len(agents.resizes), agents.resizes)
	}
}

// A detail level for one session that a command asks of this app is kept for the window the command was sent from, which may no
// longer be the focused one when the answer comes back.
func TestASessionDetailIsKeptForTheWindowThatAsked(t *testing.T) {
	d := &desk{}
	var kit *tui.Kit
	screens := append([]tui.Screen{{ID: "probe", Follows: map[string]func(*tui.Kit, string) tea.Cmd{"probe.kit": func(k *tui.Kit, _ string) tea.Cmd {
		kit = k
		return nil
	}}}}, d.switches()...)
	if _, err := tui.New(t.Context(), screens, tui.Options{Directory: t.TempDir(), Settings: map[string]string{"probe.kit": ""}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	if kit == nil {
		t.Fatal("the probe screen did not receive the kit")
	}
	kit.WM.SetSize(120, 40)
	kit.WM.AddWorkspace("1")
	d.kit, d.numbers, d.owned, d.kept, d.fresh = kit, map[string]int{}, map[string]bool{}, map[string]*agentv1.LiveSession{}, map[string]bool{}
	d.hidden, d.ending, d.releasing, d.familyID = map[string]bool{}, map[string]bool{}, map[string]context.CancelFunc{}, map[string]int{}
	d.registry = newRegistry(d)
	d.voice = d.voicing(connect.NewClient(connectinprocess.New(connect.NewServer())), nil)
	t.Cleanup(func() { _ = d.Close() })
	asked := d.start(&sessionsv1.Session{Id: "s-asked", Profile: "default"}, "default")
	other := d.start(&sessionsv1.Session{Id: "s-other", Profile: "default"}, "default")
	kit.WM.OpenHere(asked)
	kit.WM.OpenHere(other)
	if kit.Focused() != wm.Card(other) {
		t.Fatal("the window opened last should be focused")
	}
	if _, handled := asked.handleUiAction(&slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, Target: "detail",
		Argument: "everything --session"}); !handled {
		t.Fatal("the detail action was not performed")
	}
	if asked.ownDetail != "everything" || other.ownDetail != "" {
		t.Fatalf("detail of the asking window = %q, of the focused one = %q, want the level kept for the window that asked",
			asked.ownDetail, other.ownDetail)
	}
}

// runAll runs cmd and every command a batch it returns holds, and the work an asynchronous command does off the loop.
func runAll(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, sub := range msg {
			runAll(sub)
		}
	}
}
