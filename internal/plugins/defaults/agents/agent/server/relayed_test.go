package server_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentslash "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// setupCommand is a slash registrant offering /setup, which counts how often it runs.
type setupCommand struct {
	ran *atomic.Int32
}

func (c setupCommand) Commands(*config.Config) []slash.Command {
	run := func(context.Context, *slash.Call) (string, error) {
		c.ran.Add(1)
		return "Set up.", nil
	}
	return []slash.Command{{Name: "setup", Usage: "[use <name>]", Help: "Take a setup step", Run: run}}
}

// botLimits is a runner registrant that answers for icebath bot authors the way the bots relay does: skill commands and the teammate
// commands the profile lists, judged as coming from the bots relay.
type botLimits struct {
	teammate []string
}

func (botLimits) Sources() []runs.Source { return nil }

func (b botLimits) Allows(_ context.Context, _ *config.Config, _ string, author tools.Author) (runs.Allowance, bool) {
	if !strings.HasPrefix(author.ID, "bot:") {
		return runs.Allowance{}, false
	}
	return runs.Allowance{Platform: "bots", Commands: append([]string{"skill-a"}, b.teammate...)}, true
}

// TestRelayedCommandsRunOnlyWhatBotsMay verifies that a /setup another icebath's bot relays and a /yolo a room host sends are refused
// and never run when the profile lets bots run skill commands only, that the /yolo is refused as a scheduled run and leaves approvals
// on where the profile lists it among its teammate commands, and that the same /setup the local user sends runs.
func TestRelayedCommandsRunOnlyWhatBotsMay(t *testing.T) {
	commands := slash.New()
	agent, cfg, _, _, id := chattingWith(t, commands)
	agentslash.Register(&commands.Registry, agent, nil)
	ran := new(atomic.Int32)
	commands.Registry.Register(setupCommand{ran: ran})
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	limits := &botLimits{}
	host.Register(limits)
	driver := driving(agent, host)
	ctx := context.Background()
	peer := tools.Author{ID: tools.BotID("profile-b", "host-b"), Name: "Bot B", Bot: true}
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/setup use x", Author: peer}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, "Only command admins can run /setup here.") || ran.Load() != 0 {
		t.Fatalf("a relayed /setup answered %q and ran %d times, want it refused and never run", reply.Text, ran.Load())
	}
	roomHost := tools.Author{ID: tools.BotID("room-a", "install-b"), Name: "Room: Team", Bot: true}
	reply, err = driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/yolo", Author: roomHost}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, "Only command admins can run /yolo here.") || !agent.Chats().Loosens(ctx, id, "/yolo") {
		t.Fatalf("a room host's /yolo answered %q, want it refused as no command bots may run, with approvals left on", reply.Text)
	}
	// A profile that lists yolo and approve among its teammate commands still keeps its protections from a bot. A configuration holds
	// one runner, so the profile's list changes under the runner that is there.
	limits.teammate = []string{"yolo", "approve"}
	reply, err = driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/yolo", Author: roomHost}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, scheduledRefusal) || !agent.Chats().Loosens(ctx, id, "/yolo") {
		t.Fatalf("a room host's /yolo answered %q where bots may run it, want the scheduled-run refusal with approvals left on", reply.Text)
	}
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/setup use x"}}); err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 1 {
		t.Fatalf("the local user's /setup ran %d times, want once", ran.Load())
	}
}

// TestOnlySomeoneThereAnswersAnApprovalPrompt verifies that the agent's own /approve, run for a bot whose profile lists approve among
// its teammate commands or for a chat sender who scheduled it, is refused before any prompt is looked at, for a single answer as for
// one that would allow a command for good, and that the same command the local user sends reaches the session's prompts.
func TestOnlySomeoneThereAnswersAnApprovalPrompt(t *testing.T) {
	commands := slash.New()
	agent, cfg, _, _, id := chattingWith(t, commands)
	agentslash.Register(&commands.Registry, agent, nil)
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	host.Register(botLimits{teammate: []string{"approve"}})
	host.Register(fronting{allowance: runs.Allowance{Platform: "chatapp-a"}})
	driver := driving(agent, host)
	ctx := context.Background()
	const absent, reached = "cannot answer an approval prompt", "No command is waiting for your approval."
	for who, author := range map[string]tools.Author{
		"a bot":                     {ID: tools.BotID("profile-b", "host-b"), Name: "Bot B", Bot: true},
		"a chat sender's scheduled": {ID: "user-a", Name: "User A"},
	} {
		for _, text := range []string{"/approve", "/approve session", "/approve always all"} {
			reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: text, Author: author}})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(reply.Text, absent) || strings.Contains(reply.Text, reached) {
				t.Errorf("%s %s answered %q, want it refused before any prompt is looked at", who, text, reply.Text)
			}
		}
	}
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/approve always"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, reached) {
		t.Errorf("the local user's /approve answered %q, want it to reach the session's prompts", reply.Text)
	}
}
