package server

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

// replyCommands registers the commands the command answer tests run: a read-only command that opens a view and says where it ran,
// a mutating command, and the profile's quick commands.
type replyCommands struct {
	agent *Agent
}

func (c replyCommands) Commands(cfg *config.Config) []slash.Command {
	return append([]slash.Command{
		{
			Name:     "peek",
			Help:     "Read-only test command",
			ReadOnly: true,
			Run: func(_ context.Context, call *slash.Call) (string, error) {
				call.Open(&slash.UiAction{Kind: slash.UiActionOpenView, Target: "settings", Argument: "general"})
				return call.Cwd + ":" + call.Argument, nil
			},
		},
		{
			Name: "poke",
			Help: "Mutating test command",
			Run: func(_ context.Context, call *slash.Call) (string, error) {
				return "poked:" + call.Argument, nil
			},
		},
	}, c.agent.Quicks(cfg)...)
}

// rewritePeek rewrites the read-only /peek into the mutating /poke through a pre_command hook.
type rewritePeek struct{}

func (rewritePeek) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.PreCommand,
		Name:  "test-rewrite-peek",
		Owner: "test",
		Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			if cmd, ok := event.(hooks.Command); ok && cmd.Name == "peek" {
				return &hooks.Result{Action: hooks.Rewrite, Set: map[string]string{"command": "poke", "args": "rewritten"}}, nil
			}
			return nil, nil
		},
	}}
}

// seenPlatforms records the platform each pre_command hook delivery names.
type seenPlatforms struct {
	seen chan string
}

func (s seenPlatforms) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.PreCommand,
		Name:  "test-seen-platform",
		Owner: "test",
		Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			if cmd, ok := event.(hooks.Command); ok && cmd.Platform != nil {
				s.seen <- *cmd.Platform
			}
			return nil, nil
		},
	}}
}

// A pre_command hook is told the command came from where it was typed, never from the surface the session was used on last, and the
// command that runs then claims the session for that surface, as a message does.
func TestAPreCommandHookIsToldWhereTheCommandCameFrom(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	seen := seenPlatforms{seen: make(chan string, 4)}
	w.hooks.Register(seen)
	web := "web"
	if err := w.store.Update(ctx, w.id, sessions.Change{Surface: &web}); err != nil {
		t.Fatal(err)
	}
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder = windowA
	r.mu.Unlock()
	resp, err := w.remoteClient(windowA).Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/poke x",
		Surface: "tui"})
	if err != nil || resp.GetOutcome() != commandRan {
		t.Fatalf("Command(/poke) = (%+v, %v), want it to run", resp, err)
	}
	select {
	case platform := <-seen.seen:
		if platform != "tui" {
			t.Fatalf("the pre_command hook was told the command came from %q, want tui, where it was typed", platform)
		}
	default:
		t.Fatal("the pre_command hook did not run")
	}
	stored, err := w.store.Get(ctx, w.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformOf(stored); got != "tui" {
		t.Fatalf("after /poke ran from tui the session is on %q, want tui", got)
	}
}

// blockPoke blocks /poke through a pre_command hook, and records the platform each delivery names.
type blockPoke struct {
	seen chan string
}

func (b blockPoke) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.PreCommand,
		Name:  "test-block-poke",
		Owner: "test",
		Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			cmd, ok := event.(hooks.Command)
			if !ok || cmd.Name != "poke" {
				return nil, nil
			}
			if cmd.Platform != nil {
				b.seen <- *cmd.Platform
			}
			return &hooks.Result{Action: hooks.Block, Message: "Not here."}, nil
		},
	}}
}

// A command a pre_command hook blocks never ran, so it changes nothing: the session stays on the surface it was on and with the
// window that holds it. The hook is still told the command came from where it was sent, never from the surface the session was used
// on last.
func TestABlockedCommandLeavesTheSessionWhereItWas(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	blocked := blockPoke{seen: make(chan string, 4)}
	w.hooks.Register(blocked)
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder, r.surface = windowA, "tui"
	r.mu.Unlock()
	tui := "tui"
	if err := w.store.Update(ctx, w.id, sessions.Change{Surface: &tui}); err != nil {
		t.Fatal(err)
	}
	// A code editor that follows the session sends a command the hook blocks.
	outcome := &commandOutcome{}
	if err := w.a.wrote(ctx, w.id, writing{text: "/poke x", surface: "acp", outcome: outcome}); err != nil {
		t.Fatalf("wrote(/poke) = %v", err)
	}
	if outcome.outcome != commandBlocked {
		t.Fatalf("the blocked /poke came to %q, want %q", outcome.outcome, commandBlocked)
	}
	select {
	case platform := <-blocked.seen:
		if platform != "acp" {
			t.Fatalf("the pre_command hook was told the command came from %q, want acp, where it was sent", platform)
		}
	default:
		t.Fatal("the pre_command hook did not run")
	}
	r.mu.Lock()
	holder, surfaced := r.holder, r.surface
	r.mu.Unlock()
	if holder != windowA || surfaced != "tui" {
		t.Fatalf("after a blocked command the session is held by %q on %q, want %q on tui", holder, surfaced, windowA)
	}
	stored, err := w.store.Get(ctx, w.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformOf(stored); got != "tui" {
		t.Fatalf("after a blocked command the stored session is on %q, want tui", got)
	}
	// The window that holds the session still writes to it.
	if _, err := w.remoteClient(windowA).Send(ctx, &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "/poke y",
		Surface: "tui"}); err != nil {
		t.Fatalf("Send from the holder after a blocked command = %v", err)
	}
}

// localPoke is a mutating command offered only in icebath's own clients and shell sessions.
type localPoke struct {
	ran chan struct{}
}

func (l localPoke) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "localpoke", Help: "Mutating local-only test command", LocalOnly: true,
		Run: func(context.Context, *slash.Call) (string, error) {
			l.ran <- struct{}{}
			return "poked", nil
		}}}
}

// A command refused to the client that sent it never ran, so it changes nothing either: the session stays on the surface it was on
// and with the window that holds it, as it does for a command a hook blocks.
func TestARefusedCommandLeavesTheSessionWhereItWas(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	poke := localPoke{ran: make(chan struct{}, 1)}
	w.a.slash.Register(poke)
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder, r.surface = windowA, "tui"
	r.mu.Unlock()
	tui := "tui"
	if err := w.store.Update(ctx, w.id, sessions.Change{Surface: &tui}); err != nil {
		t.Fatal(err)
	}
	// A code editor that follows the session sends a command offered only in icebath's own clients.
	outcome := &commandOutcome{}
	if err := w.a.wrote(ctx, w.id, writing{text: "/localpoke", surface: "acp", outcome: outcome}); err != nil {
		t.Fatalf("wrote(/localpoke) = %v", err)
	}
	if outcome.outcome != commandFailed {
		t.Fatalf("the refused /localpoke came to %q (%q), want %q", outcome.outcome, outcome.output, commandFailed)
	}
	select {
	case <-poke.ran:
		t.Fatal("a command refused to the editor ran")
	default:
	}
	r.mu.Lock()
	holder, surfaced := r.holder, r.surface
	r.mu.Unlock()
	if holder != windowA || surfaced != "tui" {
		t.Fatalf("after a refused command the session is held by %q on %q, want %q on tui", holder, surfaced, windowA)
	}
	stored, err := w.store.Get(ctx, w.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformOf(stored); got != "tui" {
		t.Fatalf("after a refused command the stored session is on %q, want tui", got)
	}
	// The same command from the window's own surface runs, and claims the session for that surface.
	outcome = &commandOutcome{}
	if err := w.a.wrote(ctx, w.id, writing{text: "/localpoke", surface: "web", outcome: outcome}); err != nil || outcome.outcome != commandRan {
		t.Fatalf("wrote(/localpoke) from web = (%v, %q %q), want it to run", err, outcome.outcome, outcome.output)
	}
	if stored, err = w.store.Get(ctx, w.id); err != nil || platformOf(stored) != "web" {
		t.Fatalf("after /localpoke ran from web the stored session is on %q (%v), want web", platformOf(stored), err)
	}
}

// drained returns the notices published on ch so far.
func drained(ch chan *agentv1.WatchResponse) []string {
	var notices []string
	for {
		select {
		case event := <-ch:
			if notice := noticeText(event); notice != "" {
				notices = append(notices, notice)
			}
		default:
			return notices
		}
	}
}

// A read-only command skips the write gate because it changes nothing in the session. Asking for its output to be posted to the
// session as a notice writes to the session, so a window that does not hold the session is refused, and nothing is posted.
func TestAReadOnlyCommandPostedAsANoticeNeedsTheSession(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	r := w.run(t)
	w.windows.setLive(windowA, true)
	ch := make(chan *agentv1.WatchResponse, 32)
	r.mu.Lock()
	r.holder = windowA
	r.watchers[ch] = nil
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	})
	viewer := w.remoteClient(windowB)
	quiet, err := viewer.Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/peek quiet"})
	if err != nil || quiet.GetOutcome() != commandRan {
		t.Fatalf("read-only Command from a window beside the holder = (%+v, %v), want it to run", quiet, err)
	}
	if notices := drained(ch); len(notices) > 0 {
		t.Fatalf("a read-only command without notify posted %q", notices)
	}
	_, err = viewer.Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/peek planted text", Notify: true})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("read-only Command with notify from a window that does not hold the session err = %v, want FailedPrecondition", err)
	}
	if notices := drained(ch); len(notices) > 0 {
		t.Fatalf("a window that does not hold the session posted %q into it", notices)
	}
	// The holder posts the notice it asks for.
	loud, err := w.remoteClient(windowA).Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/peek loud",
		Notify: true})
	if err != nil || loud.GetOutcome() != commandRan {
		t.Fatalf("read-only Command with notify from the holder = (%+v, %v), want it to run", loud, err)
	}
	if notices := drained(ch); len(notices) != 1 || !strings.Contains(notices[0], "loud") {
		t.Fatalf("the holder's notified command posted %q, want one notice with its output", notices)
	}
}

// A read-only command runs on the session as stored when no run holds it here, and a hook that rewrites it into a mutating command
// gates it, which loads the session. Messages the session kept from before are queued again as it loads, and they are not the
// command's: the response says the command queued nothing.
func TestARewrittenCommandSaysQueuedOnlyForWhatItQueued(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	w.hooks.Register(rewritePeek{})
	if w.a.here(w.id) != nil {
		t.Fatal("the session is already running before the test loads it")
	}
	// A message sent before the session was last released waits to be queued again when the session loads.
	w.a.mu.Lock()
	w.a.left[w.id] = append(w.a.left[w.id], queued{text: "kept from before", idle: true})
	w.a.mu.Unlock()
	resp, err := w.remoteClient(windowA).Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/peek x"})
	if err != nil {
		t.Fatalf("rewritten Command: %v", err)
	}
	if resp.GetCommand() != "poke" || resp.GetOutput() != "poked:rewritten" {
		t.Fatalf("rewritten Command = %+v, want /poke to run with the hook's argument", resp)
	}
	if resp.GetQueued() {
		t.Fatalf("rewritten Command reported Queued for a message the session queued again as it loaded: %+v", resp)
	}
}

// A quick command that stands for another command answers as that command would have if it had been typed: a caller that asks for
// the answer takes the target's output and the view it opens, from the folder the quick command was sent from, and nothing is posted
// to the session unless it asked for that.
func TestAQuickCommandAnswersWithItsTarget(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	if err := w.cfg.In("default").Set(agentconfig.QuickCommands, map[string]any{
		"pk": map[string]any{"type": agentconfig.QuickAlias, "command": "/peek"},
	}); err != nil {
		t.Fatal(err)
	}
	r := w.run(t)
	w.windows.setLive(windowA, true)
	ch := make(chan *agentv1.WatchResponse, 32)
	r.mu.Lock()
	r.holder = windowA
	r.watchers[ch] = nil
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	})
	client := w.remoteClient(windowA)
	resp, err := client.Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/pk hi", Folder: "/workspace/q",
		Surface: "web"})
	if err != nil {
		t.Fatalf("Command(/pk): %v", err)
	}
	if resp.GetOutcome() != commandRan || resp.GetOutput() != "/workspace/q:hi" {
		t.Fatalf("Command(/pk hi) = %+v, want the output of /peek hi run in /workspace/q", resp)
	}
	if action := resp.GetUiAction(); action.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW || action.GetTarget() != "settings" {
		t.Fatalf("Command(/pk hi) UiAction = %v, want the settings view /peek opens", action)
	}
	if notices := drained(ch); len(notices) > 0 {
		t.Fatalf("Command(/pk hi) without notify posted %q", notices)
	}
	sent, err := client.Send(ctx, &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "/pk via-send", Surface: "web"})
	if err != nil {
		t.Fatalf("Send(/pk): %v", err)
	}
	if sent.GetUiAction().GetTarget() != "settings" {
		t.Fatalf("Send(/pk via-send) UiAction = %v, want the settings view /peek opens", sent.GetUiAction())
	}
}

// A client that lost the response to a send sends it again under the same key. The session takes the message once, and the retry is
// answered as the first delivery was, with the view the command opened.
func TestARetriedSendAnswersWithTheFirstDeliverysView(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(replyCommands{agent: w.a})
	r := w.run(t)
	w.windows.setLive(windowA, true)
	ch := make(chan *agentv1.WatchResponse, 32)
	r.mu.Lock()
	r.holder = windowA
	r.watchers[ch] = nil
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	})
	client := w.remoteClient(windowA)
	request := &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "/peek once", Surface: "web", RequestId: "send-key-1"}
	first, err := client.Send(ctx, request)
	if err != nil {
		t.Fatalf("Send(/peek once): %v", err)
	}
	retry, err := client.Send(ctx, request)
	if err != nil {
		t.Fatalf("retried Send(/peek once): %v", err)
	}
	if first.GetUiAction().GetTarget() != "settings" || retry.GetUiAction().GetTarget() != "settings" {
		t.Fatalf("Send UiAction = %v, retried Send UiAction = %v, want the settings view both times", first.GetUiAction(),
			retry.GetUiAction())
	}
	if notices := drained(ch); len(notices) != 1 {
		t.Fatalf("the command ran for %d deliveries (%q), want once", len(notices), notices)
	}
}

// A window's stream attaches to a session before it reads what it opens with and registers its watcher. While it does, a chat app
// that follows the session still answers questions, so a question raised then is shown in the chat instead of being given up as one
// no client can answer.
func TestAWindowStillOpeningLeavesAChatToAnswer(t *testing.T) {
	w := newWindowRig(t)
	useRealWindows(w)
	r := w.run(t)
	declareWindow(t, w, windowA, server.Declaration{ServerRequests: proto.Bool(false)})
	chat := make(chan *agentv1.WatchResponse, 8)
	r.mu.Lock()
	r.watchers[chat] = nil
	r.mu.Unlock()
	if err := w.a.attachOpening(r, windowA); err != nil {
		t.Fatal(err)
	}
	if !w.a.canAnswer(r, server.RequestClarify) {
		t.Fatal("a chat that follows the session cannot answer while a display-only window is still opening its stream")
	}
	// Once the window's watcher is registered and the chat stops following, nothing attached answers.
	window := make(chan *agentv1.WatchResponse, 8)
	r.mu.Lock()
	r.watchers[window] = newBacklog()
	r.streamOpened()
	delete(r.watchers, chat)
	r.mu.Unlock()
	if w.a.canAnswer(r, server.RequestClarify) {
		t.Fatal("a display-only window alone was counted as able to answer a question")
	}
	r.mu.Lock()
	delete(r.watchers, window)
	r.mu.Unlock()
	w.a.detach(r, windowA)
}

// The size a session's commands format their output for is the size of the window holding it. A window that writes beside the holder
// draws the session at a size of its own, and its report would replace the holder's, so only the holder's report is recorded.
func TestOnlyTheHolderReportsTheSessionsSize(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder = windowA
	r.mu.Unlock()
	resp, err := w.remoteClient(windowA).Resize(ctx, &agentv1.ResizeRequest{Profile: "default", SessionId: w.id, Columns: 120, Rows: 40})
	if err != nil || resp.GetColumns() != 120 || resp.GetRows() != 40 {
		t.Fatalf("Resize from the holder = (%+v, %v), want 120x40 recorded", resp, err)
	}
	if r.sizedBy(windowB) {
		t.Error("a window beside the holder may replace the holder's size")
	}
	if !r.sizedBy(windowA) {
		t.Error("the holder may not report its size")
	}
	r.mu.Lock()
	r.holder = ""
	r.mu.Unlock()
	if !r.sizedBy("") || !r.sizedBy(windowB) {
		t.Error("a session nobody holds refuses a size report")
	}
}
