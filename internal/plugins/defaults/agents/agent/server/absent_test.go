package server_test

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	accessslash "github.com/lotekrelay/icebath/v2/internal/gateway/access/slash"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	agentslash "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fronting is a runner registrant that answers for chat app senders the way the chat app fronting a session does: with allowance for
// the session it names, or for every session when it names none. It leaves icebath bots to whoever answers for them.
type fronting struct {
	session   string
	allowance runs.Allowance
}

func (fronting) Sources() []runs.Source { return nil }

func (f fronting) Allows(_ context.Context, _ *config.Config, session string, author tools.Author) (runs.Allowance, bool) {
	if strings.HasPrefix(author.ID, "bot:") || f.session != "" && session != f.session {
		return runs.Allowance{}, false
	}
	return f.allowance, true
}

// skillCommand is a slash registrant offering the skill command /skill-a and the plain command /setup, each counting its runs.
type skillCommand struct {
	skilled, plain *atomic.Int32
}

func (c skillCommand) Commands(*config.Config) []slash.Command {
	counted := func(count *atomic.Int32) func(context.Context, *slash.Call) (string, error) {
		return func(context.Context, *slash.Call) (string, error) {
			count.Add(1)
			return "Ran.", nil
		}
	}
	return []slash.Command{{Name: "skill-a", Help: "Run skill A", Skill: true, Run: counted(c.skilled)},
		{Name: "setup", Usage: "[use <name>]", Help: "Take a setup step", Run: counted(c.plain)}}
}

// TestCommandsSetFromAChatNeverChangeWhoReachesTheBot verifies, through the driver and the real /pairing command, that a /pairing add
// a member of a group chat scheduled is refused and adds nobody although a window used the session last, that the same command an
// approver scheduled from a direct chat is refused as a scheduled run while their scheduled /pairing list still answers, and that the
// local user's own scheduled /pairing add adds the person.
func TestCommandsSetFromAChatNeverChangeWhoReachesTheBot(t *testing.T) {
	commands := slash.New()
	var engine *access.Access
	agent, cfg, store, _, _ := chattingOver(t, commands, func(cfg *config.Config, stores *sessions.Registry) {
		cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
		accessconfig.Register(cfg)
		telegram := gatewayconfig.Platform("telegram")
		cfg.Register(config.Sections{{Key: telegram, Parent: gatewayconfig.Key, Title: "Telegram",
			Settings: access.Settings(telegram, access.Shape{Env: "TELEGRAM", Groups: true})}})
		engine = access.New(cfg)
		engine.Listing(func(*config.Config) []access.App {
			return []access.App{{Name: "telegram", Title: "Telegram", On: true}}
		})
		accessslash.Register(commands, cfg, engine, stores)
	})
	ctx := context.Background()
	settings := cfg.In("default")
	if err := settings.Set(accessconfig.Admins, []string{"telegram:user-c"}); err != nil {
		t.Fatal(err)
	}
	// Each session is a chat's that a window used last, so its stored surface is the window's.
	held := func(kind, user string) string {
		t.Helper()
		session, err := store.Create(ctx, &sessionsv1.Session{Directory: t.TempDir(), Profile: "default", Source: "telegram",
			Peer: &sessionsv1.Peer{ChatType: kind, ChatId: "chat-" + user, UserId: user}})
		if err != nil {
			t.Fatal(err)
		}
		window := "tui"
		if err := store.Update(ctx, session.GetId(), sessions.Change{Surface: &window}); err != nil {
			t.Fatal(err)
		}
		return session.GetId()
	}
	approved := func() []string {
		t.Helper()
		people, _, err := engine.People(settings)
		if err != nil {
			t.Fatal(err)
		}
		var users []string
		for _, person := range people {
			users = append(users, person.User)
		}
		return users
	}
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	host.Register(fronting{allowance: runs.Allowance{Platform: "telegram"}})
	driver := driving(agent, host)
	group := held(access.Group, "user-a")
	member := tools.Author{ID: "user-a", Name: "User A"}
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: group, Text: "/pairing add telegram user-b",
		Author: member}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, "Only approvers in a direct chat") || len(approved()) != 0 {
		t.Fatalf("a group member's scheduled /pairing add answered %q with %v approved, want it refused and nobody added", reply.Text,
			approved())
	}
	direct := held(access.Direct, "user-c")
	approver := tools.Author{ID: "user-c", Name: "User C"}
	reply, err = driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: direct, Text: "/pairing add telegram user-b",
		Author: approver}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, scheduledRefusal) || len(approved()) != 0 {
		t.Fatalf("an approver's scheduled /pairing add answered %q with %v approved, want the scheduled-run refusal and nobody added",
			reply.Text, approved())
	}
	reply, err = driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: direct, Text: "/pairing list",
		Author: approver}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, "No pending requests") {
		t.Fatalf("an approver's scheduled /pairing list answered %q, want the list", reply.Text)
	}
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: group,
		Text: "/pairing add telegram user-b"}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(approved(), []string{"user-b"}) {
		t.Fatalf("approved after the local user's scheduled /pairing add = %v, want user-b", approved())
	}
}

// TestCommandsNobodyAnswersForRunOnlySkillCommands verifies that a command sent for a chat sender runs only the profile's skill
// commands when no chat answers for that sender, with or without an ID, that it is judged as coming from somewhere other than this
// computer, that a run in a session of its own is held to the list of the session it was asked from, and that the same commands the
// local user schedules run as before.
func TestCommandsNobodyAnswersForRunOnlySkillCommands(t *testing.T) {
	commands := slash.New()
	agent, cfg, store, _, id := chattingWith(t, commands)
	agentslash.Register(&commands.Registry, agent, nil)
	ran := skillCommand{skilled: new(atomic.Int32), plain: new(atomic.Int32)}
	commands.Registry.Register(ran)
	var platforms []string
	commands.Registry.Register(seen{platforms: &platforms})
	ctx := context.Background()
	// A window used the session last, so its stored surface is the window's.
	window := "tui"
	if err := store.Update(ctx, id, sessions.Change{Surface: &window}); err != nil {
		t.Fatal(err)
	}
	sender := tools.Author{ID: "user-a", Name: "User A"}
	driver := driving(agent, nil)
	for who, author := range map[string]tools.Author{"a sender nobody answers for": sender, "a sender with a name and no ID": {Name: "User B"}} {
		before := ran.skilled.Load()
		reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Source: "loop", Session: id, Text: "/setup use x",
			Author: author}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(reply.Text, "Only command admins can run /setup here.") || ran.plain.Load() != 0 {
			t.Fatalf("/setup scheduled by %s answered %q and ran %d times, want it refused and never run", who, reply.Text, ran.plain.Load())
		}
		if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Source: "loop", Session: id, Text: "/skill-a",
			Author: author}}); err != nil {
			t.Fatal(err)
		}
		if ran.skilled.Load() != before+1 {
			t.Fatalf("/skill-a scheduled by %s ran %d times, want once more", who, ran.skilled.Load()-before)
		}
	}
	// The unanswered command is judged as coming from its source, never from the window that used the session last.
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Source: "loop", Session: id, Text: "/skill-b",
		Author: sender}}); err != nil {
		t.Fatal(err)
	}
	if len(platforms) != 1 || platforms[0] != "loop" {
		t.Fatalf("platforms an unanswered scheduled command was judged as coming from = %v, want [loop]", platforms)
	}
	// A run in a session of its own, as a batch row is, answers to the chat of the session it was asked from.
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	host.Register(fronting{session: id, allowance: runs.Allowance{Platform: "chatapp-a", Commands: []string{"help", "whoami", "setup"}}})
	driver = driving(agent, host)
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Source: "batch", Directory: t.TempDir(), Asked: id,
		Text: "/setup use x", Author: sender, Unattended: true}}); err != nil {
		t.Fatal(err)
	}
	if ran.plain.Load() != 1 {
		t.Fatalf("/setup in a row asked from a session whose chat allows it ran %d times, want once", ran.plain.Load())
	}
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Source: "batch", Directory: t.TempDir(), Asked: id,
		Text: "/skill-a", Author: sender, Unattended: true}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, "Only command admins can run /skill-a here.") {
		t.Fatalf("/skill-a in a row asked from a session whose chat does not allow it answered %q, want it refused", reply.Text)
	}
	// What the local user schedules runs as before, in the session's own surface.
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/setup use x"}}); err != nil {
		t.Fatal(err)
	}
	if ran.plain.Load() != 2 {
		t.Fatalf("the local user's scheduled /setup ran %d times in all, want twice", ran.plain.Load())
	}
}

// seen is a slash registrant whose skill command /skill-b records the platform each call is judged as coming from.
type seen struct {
	platforms *[]string
}

func (s seen) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "skill-b", Help: "Run skill B", Skill: true, Run: func(_ context.Context, call *slash.Call) (string, error) {
		*s.platforms = append(*s.platforms, call.Platform)
		return "Ran.", nil
	}}}
}

// handed is a runner driver that hands each run it is given to the test and answers at once.
type handed struct {
	runs chan *runs.Run
}

func (handed) Sources() []runs.Source { return nil }

func (d handed) Drive(_ context.Context, run *runs.Run) (runs.Reply, error) {
	d.runs <- run
	return runs.Reply{Session: run.Session, Text: "Done."}, nil
}

func (handed) Note(context.Context, string, string) error { return nil }

func (handed) Idle(string) bool { return true }

// TestBackgroundTasksRunAsWhoeverAskedForThem verifies that a /bg task a chat sender starts is dispatched as that sender and names
// the session it was asked from, whose chat decides what a command in it may run, and that the local user's task carries no sender.
func TestBackgroundTasksRunAsWhoeverAskedForThem(t *testing.T) {
	commands := slash.New()
	var stores *sessions.Registry
	agent, cfg, _, wires, id := chattingOver(t, commands, func(_ *config.Config, registry *sessions.Registry) { stores = registry })
	// A task starts only on a model that can be reached, so the provider gets a transport. The runs are handed over and never driven.
	wires.Register(&taped{})
	host := runs.New(cfg, nil, stores, nil)
	t.Cleanup(func() { host.Close() })
	drove := handed{runs: make(chan *runs.Run, 1)}
	host.Register(drove)
	agent.Drives(host)
	ctx := context.Background()
	sender := tools.Author{ID: "user-a", Name: "User A"}
	for who, by := range map[string]tools.Author{"a chat sender": sender, "the local user": {}} {
		if _, err := agent.Background(tools.WithAuthor(ctx, by), id, "/setup use x"); err != nil {
			t.Fatalf("starting a background task for %s: %v", who, err)
		}
		run := <-drove.runs
		if run.Author != by || run.Asked != id || run.Parent != id || run.Text != "/setup use x" {
			t.Errorf("background task of %s ran as %+v, asked from %q under parent %q with %q; want %+v asked from and under %s", who,
				run.Author, run.Asked, run.Parent, run.Text, by, id)
		}
	}
}

// TestAScheduledApproveAnswersNoPrompt verifies X414 R13 D4: scheduled and relayed /approve runs
// leave pending approval prompts unanswered, while plain local calls resolve them, and a guarded context
// blocks approvals.Session while permitting approvals.Once.
func TestAScheduledApproveAnswersNoPrompt(t *testing.T) {
	commands := slash.New()
	agent, cfg, _, _, appr, id := chattingWithApprovals(t, commands, nil)
	agentslash.Register(&commands.Registry, agent, nil)
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	host.Register(botLimits{teammate: []string{"approve"}})
	host.Register(fronting{allowance: runs.Allowance{Platform: "chatapp-a"}})
	driver := driving(agent, host)
	ctx := context.Background()

	openPrompt := func(key string) (<-chan error, func()) {
		t.Helper()
		appr.Watch(id, func() {})
		ready := make(chan struct{}, 1)
		stopObserve := appr.Observe(func(session string, prompts []approvals.Prompt) {
			if session == id && len(prompts) > 0 {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		})
		promptCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- appr.Gate(promptCtx, approvals.Context{
				Config:  cfg.In("default"),
				Session: id,
				Source:  "tui",
				Viewer:  true,
			}, tools.Gate{
				Key:         key,
				Target:      "echo " + key,
				Description: "run " + key,
				Strict:      true,
			})
		}()
		select {
		case <-ready:
		case err := <-done:
			stopObserve()
			cancel()
			t.Fatalf("Gate returned early without prompting: %v", err)
		case <-time.After(5 * time.Second):
			stopObserve()
			cancel()
			t.Fatal("timed out waiting for pending approval prompt")
		}
		stopObserve()
		return done, cancel
	}

	done, cancel := openPrompt("scheduled-check")
	defer cancel()

	// Bot and scheduled chat runs must leave the prompt pending and return the absent-sender refusal.
	for name, author := range map[string]tools.Author{
		"bot":  {ID: "bot:peer-a/room-a", Bot: true},
		"chat": {ID: "user-a"},
	} {
		reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{
			Profile: "default",
			Session: id,
			Text:    "/approve always",
			Author:  author,
		}})
		if err != nil {
			t.Fatalf("%s drive error: %v", name, err)
		}
		if !strings.Contains(reply.Text, "Answer this prompt in the chat it was asked in.") {
			t.Fatalf("%s /approve reply = %q, want absent-sender refusal", name, reply.Text)
		}
		if pending := appr.Pending(id); len(pending) != 1 {
			t.Fatalf("pending prompts after %s /approve = %d, want 1", name, len(pending))
		}
	}

	// Plain local Approve resolves the pending prompt.
	count, err := agent.Approve(ctx, id, approvals.Answer{Choice: approvals.Always})
	if err != nil || count != 1 {
		t.Fatalf("plain Approve(always) = (%d, %v), want (1, nil)", count, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Gate returned error after plain approval: %v", err)
	}
	if pending := appr.Pending(id); len(pending) != 0 {
		t.Fatalf("pending prompts after plain approval = %d, want 0", len(pending))
	}

	// Under tools.WithGuard with no author, approvals.Session is refused with the guard text, while approvals.Once resolves it.
	done2, cancel2 := openPrompt("guarded-check")
	defer cancel2()

	const guardMsg = "only admins may widen session approvals"
	guarded := tools.WithGuard(ctx, guardMsg)
	if count, err := agent.Approve(guarded, id, approvals.Answer{Choice: approvals.Session}); err == nil || !strings.Contains(err.Error(), guardMsg) || count != 0 {
		t.Fatalf("guarded Approve(session) = (%d, %v), want (0, error containing %q)", count, err, guardMsg)
	}
	if pending := appr.Pending(id); len(pending) != 1 {
		t.Fatalf("pending prompts after refused guarded session approve = %d, want 1", len(pending))
	}
	if count, err := agent.Approve(guarded, id, approvals.Answer{Choice: approvals.Once}); err != nil || count != 1 {
		t.Fatalf("guarded Approve(once) = (%d, %v), want (1, nil)", count, err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("Gate returned error after guarded once approval: %v", err)
	}
}
