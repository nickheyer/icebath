package slash

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/update"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type Agent interface {
	Title(sessionID, title string) (string, error)
	Retry(ctx context.Context, sessionID string) error
	Undo(sessionID string, count int) (string, error)
	Undoable(sessionID string, count int) error
	Approve(ctx context.Context, sessionID string, answer approvals.Answer) (int, error)
	Deny(sessionID string, answer approvals.Answer) (int, error)
	Yolo(ctx context.Context, sessionID string) (string, error)
	Confirm(ctx context.Context, sessionID, command, detail string) (bool, string, error)
	SetModel(ctx context.Context, sessionID, provider, model string, clear bool) (string, error)
	// SwitchModel changes the session's model and effort for the given scope (session, global, or once).
	SwitchModel(ctx context.Context, sessionID, provider, model, effort, reach string) (string, error)
	SetEffort(ctx context.Context, sessionID, effort string, clear bool) (string, error)
	// SetModelEffort sets the default reasoning effort for the active model across the profile, or clears it.
	SetModelEffort(ctx context.Context, sessionID, effort string, clear bool) (string, error)
	// SetProfileEffort sets the reasoning effort new sessions of the profile start with, or clears it, and the session follows it.
	SetProfileEffort(ctx context.Context, sessionID, effort string, clear bool) (string, error)
	SetBusy(ctx context.Context, sessionID, mode string, clear bool) (string, error)
	SetAccount(ctx context.Context, sessionID, provider, account, onExhausted string, retry, clear bool) (*agentv1.SetAccountResponse, error)
	ModelNow(ctx context.Context, sessionID string) (string, error)
	EffortNow(sessionID string) (string, error)
	// Picks reports whether the command running in ctx came from a chat app that shows a question as choices to tap, where a bare
	// command opens one of the pickers below.
	Picks(ctx context.Context) bool
	// Interactive pickers for chat platforms when a command is invoked without arguments.
	PickModel(ctx context.Context, sessionID string) (string, error)
	PickEffort(ctx context.Context, sessionID string) (string, error)
	PickSpeed(ctx context.Context, sessionID string) (string, error)
	PickPersonality(ctx context.Context, sessionID string) (string, error)
	BusyNow(sessionID string) (string, error)
	// Status describes the session. Local is false for a chat sender, who is not shown where the session's files are on the host.
	Status(sessionID string, local bool) (string, error)
	Approvals(ctx context.Context, sessionID, argument string) (string, error)
	Profile(ctx context.Context, sessionID, name string) (string, error)
	Diff(ctx context.Context, sessionID, argument string) (string, error)
	Personality(ctx context.Context, sessionID, name string) (string, error)
	Usage(ctx context.Context, sessionID, argument string) (string, error)
	RefreshModels(ctx context.Context, sessionID string) error
	Compact(ctx context.Context, sessionID, argument string) (string, error)
	Context(ctx context.Context, sessionID, argument string) (string, error)
	Agents(ctx context.Context, sessionID, argument string) (string, error)
	Delegation(ctx context.Context, sessionID, argument string) (string, error)
	// Choices returns completion values for command arguments (delegation, model, provider, or account).
	Choices(ctx context.Context, cfg *config.Config, sessionID, kind string) []slash.Value
	Review(ctx context.Context, sessionID, instructions string) (string, error)
	SteerMessage(ctx context.Context, sessionID, text string) (string, error)
	QueueMessage(ctx context.Context, sessionID, text string) (string, error)
	QueueList(sessionID string) (string, error)
	EditQueued(ctx context.Context, sessionID string, n int, text string) (string, error)
	// QueuedText says what waiting message n holds and how to replace it.
	QueuedText(ctx context.Context, sessionID string, n int) (string, error)
	// Rewind lists the session's messages by number, rewinds to before message n and sends new text in its place, or starts a branch
	// of the session before it (/rewind).
	Rewind(ctx context.Context, sessionID, argument string) (string, string, error)
	// History lists the messages the person sent in the session, numbered as /rewind numbers them.
	History(ctx context.Context, sessionID string) (string, error)
	// Replay lists, shows or loads the saved subagent fan-outs of the session's replies (/replay).
	Replay(ctx context.Context, sessionID, argument string) (string, error)
	// ReplayDiff compares two saved subagent fan-outs of the session (/replay-diff).
	ReplayDiff(ctx context.Context, sessionID, argument string) (string, error)
	// Image stages an image, PDF pages or a file from the server's computer for the session's next message (/image).
	Image(ctx context.Context, sessionID, argument string) (string, error)
	// DeleteSession deletes the session, after the person confirms, and starts a new one in its place (/delete).
	DeleteSession(ctx context.Context, sessionID string) (string, string, error)
	RemoveQueued(ctx context.Context, sessionID string, n int) (string, error)
	MoveQueued(ctx context.Context, sessionID string, n, to int) (string, error)
	SteerQueued(ctx context.Context, sessionID string, n int) (string, error)
	ReleaseQueue(ctx context.Context, sessionID string) (string, error)
	ClearQueue(ctx context.Context, sessionID string) (string, error)
	Plan(ctx context.Context, sessionID, task string) (string, error)
	Init(ctx context.Context, sessionID, notes string) (string, error)
	Reload(ctx context.Context, sessionID string) (string, error)
	SideQuestion(ctx context.Context, sessionID, question string) (string, error)
	Background(ctx context.Context, sessionID, prompt string) (string, error)
	SpeedNow(sessionID string) (string, error)
	SetSpeed(ctx context.Context, sessionID, speed string, clear bool) (string, error)
	// SetProfileSpeed sets the fast tier for new sessions in the profile, or clears it.
	SetProfileSpeed(ctx context.Context, sessionID, speed string, clear bool) (string, error)
	// ToggleSpeed toggles fast mode for the session or (with global) the profile.
	ToggleSpeed(ctx context.Context, sessionID string, global bool) (string, error)
	GoalStatus(ctx context.Context, sessionID string) (string, error)
	ShowGoal(ctx context.Context, sessionID string) (string, error)
	SetGoal(ctx context.Context, sessionID, text string, draft, keep bool) (string, *agentv1.Goal, error)
	PauseGoal(ctx context.Context, sessionID string) (string, *agentv1.Goal, error)
	ResumeGoal(ctx context.Context, sessionID string) (string, *agentv1.Goal, error)
	ClearGoal(ctx context.Context, sessionID string) (string, error)
	WaitGoal(ctx context.Context, sessionID string, pid int, reason string) (string, error)
	UnwaitGoal(ctx context.Context, sessionID string) (string, *agentv1.Goal, error)
	Gates(ctx context.Context, sessionID string) (string, error)
	// AddGate adds a quality gate. Freeze names files or folders whose content must not change after the gate is added.
	AddGate(ctx context.Context, sessionID, command string, freeze []string) (string, *agentv1.Goal, error)
	// FallbackReport checks the fallback models of the session's profile, and with live sends each ready one a short request.
	FallbackReport(ctx context.Context, sessionID string, live bool) (string, error)
	RemoveGate(ctx context.Context, sessionID string, n int) (string, *agentv1.Goal, error)
	ClearGates(ctx context.Context, sessionID string) (string, *agentv1.Goal, error)
	Subgoals(ctx context.Context, sessionID string) (string, error)
	AddSubgoal(ctx context.Context, sessionID, text string) (string, *agentv1.Goal, error)
	RemoveSubgoal(ctx context.Context, sessionID string, n int) (string, *agentv1.Goal, error)
	ClearSubgoals(ctx context.Context, sessionID string) (string, *agentv1.Goal, error)
	Mixtures(sessionID string) (string, error)
	SetMixture(ctx context.Context, sessionID, name string, clear bool) (string, error)
	MixtureMessage(ctx context.Context, sessionID, text string) (string, error)
	Continue(ctx context.Context, sessionID string) (string, error)
	// RenewSession ends the session and starts the one that replaces it in the same folder.
	RenewSession(ctx context.Context, sessionID, title string) (string, error)
	// Goals lists standing goals for profile, or all past and active goals when all is true.
	Goals(ctx context.Context, profile string, all bool) ([]*agentv1.Goal, error)
	// Battery reports battery status for the server host machine.
	Battery() *agentv1.BatteryResponse
	// Recalled returns the messages a person sent in the session, newest first, when the session belongs to cfg's profile.
	Recalled(ctx context.Context, cfg *config.Config, sessionID string) []string
	// Quicks returns user-defined quick commands for the profile.
	Quicks(cfg *config.Config) []slash.Command
}

type commands struct {
	registry *slash.Registry
	agent    Agent
}

// Registers user-defined quick commands after built-ins so they never shadow core commands.
type quicks struct {
	agent Agent
}

func (q quicks) Commands(cfg *config.Config) []slash.Command {
	return q.agent.Quicks(cfg)
}

// recalls completes a typed line from the messages a person sent earlier in the session.
type recalls struct {
	agent Agent
}

func (recalls) Commands(*config.Config) []slash.Command {
	return nil
}

func (r recalls) Recall(ctx context.Context, cfg *config.Config, session string) []string {
	return r.agent.Recalled(ctx, cfg, session)
}

// Register adds the agent's commands to registry. chat answers /verbose sent from a chat app.
func Register(registry *slash.Registry, agent Agent, chat ChatVerbose) {
	registry.Register(commands{registry: registry, agent: agent})
	registry.Register(statusCommands{agent: agent, chat: chat})
	registry.Register(viewCommands{agent: agent})
	registry.Register(quicks{agent: agent})
	registry.Register(recalls{agent: agent})
	// Register path argument completion across all slash commands (values.go).
	registry.Register(paths{})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "help", Usage: "[skills|filter]", Help: "List the commands, or only the matching ones", Run: c.help,
			Sessionless: true, ReadOnly: true},
		{Name: "title", Aliases: []string{"rename"}, Usage: "[title]", Help: "Show or set the title of the session", Run: c.title},
		{Name: "retry", Help: "Send your last message again for a new reply", Run: c.retry, Steers: true, Busy: slash.BusyIdle},
		{Name: "undo", Usage: "[n]", Help: "Take back your last n messages and their replies", Run: c.undo, Steers: true, Busy: slash.BusyIdle},
		{Name: "rewind", Usage: RewindUsage, Help: "Take back one of your messages with everything after it and send new text in its place",
			Run: c.rewind, Steers: true, Busy: slash.BusyIdle},
		{Name: "history", Help: "List the messages you sent in this session, numbered as /rewind numbers them", Run: c.history,
			ReadOnly: true},
		{Name: "replay", Usage: ReplayUsage, Help: "Show the subagents a reply started, saved when the reply ended", Run: c.replay,
			ReadOnly: true, UiAction: slash.OpenView("agents")},
		{Name: "replay-diff", Usage: ReplayDiffUsage, Help: "Compare the subagents of two replies", Run: c.replayDiff, ReadOnly: true},
		// A chat sender reaches the server's files only through the agent's tools, under the chat's tool limits and its approvals, so
		// attaching one directly is kept to icebath's clients.
		{Name: "image", Usage: ImageUsage, Help: "Attach an image, PDF pages or a file from the server's computer to your next message",
			Run: c.image, Who: []slash.Who{{Callers: slash.Clients, Because: "attaches a file from the server's computer"}}},
		{Name: "delete", Help: "Delete this session and start a new one in its place", Run: c.deleteSession, Steers: true,
			Busy: slash.BusyStop},
		// Answering a prompt is held to the grant AgentService.Approve and Deny hold. An answer for the session or for good is held to the
		// grant of ApprovalsService.Allow by Approve itself, after the check that refuses a scheduled or relayed sender any answer.
		{Name: "approve", Usage: "[session|always] [all]", Help: "Approve the pending risky command", Run: c.approve, Steers: true,
			Who: []slash.Who{{Grant: server.CanApprove}}},
		{Name: "deny", Usage: "[all] [reason]", Help: "Deny the pending risky command", Run: c.deny, Steers: true,
			Who: []slash.Who{{Grant: server.CanApprove}}},
		{Name: "yolo", Help: "Skip approvals in this session, or ask again", Run: c.yolo},
		{Name: "status", Help: "Show the state of this session (/system shows the full install)", Run: c.status, ReadOnly: true},
		{Name: "reasoning", Usage: ReasoningUsage, Help: "Set reasoning effort for this session or for this model globally",
			Run: c.reasoning, Values: c.efforts},
		{Name: "approvals", Usage: ApprovalsUsage,
			Help: "Choose when the agent asks before risky commands, edit what runs without asking, and check a command", Run: c.approvals,
			UiAction: slash.OpenView("approvals")},
		{Name: "diff", Usage: "[staged|all|session] [--stat] [path...]",
			Help: "Show git changes in this directory", Run: c.diff, ReadOnly: true},
		{Name: "version", Aliases: []string{"v"}, Help: "Show the icebath version", Run: c.version, Sessionless: true, ReadOnly: true},
		{Name: "profile", Usage: "[profile]", Help: "Show or switch this session's profile", Run: c.profile, Busy: slash.BusyIdle},
		{Name: "model", Usage: ModelUsage, Help: "Switch this session's model", Run: c.model, Values: c.models,
			UiAction: slash.OpenView("model")},
		{Name: "personality", Usage: "[name|none]", Help: "Choose the agent's personality", Run: c.personality,
			Values: personalities},
		{Name: "usage", Usage: "[reset [--force]]", Help: "Show tokens used and your account's limits", Run: c.usage},
		{Name: "compress", Aliases: []string{"compact"}, Usage: "[here [N] | focus topic] [--preview] [--aggressive]",
			Help: "Summarize older messages to free context", Run: c.compress},
		{Name: "context", Aliases: []string{"ctx"}, Usage: "[all]",
			Help: "Show what fills the model's context window", Run: c.context, ReadOnly: true},
		{Name: "agents", Aliases: []string{"tasks"}, Usage: "[pause|resume|status]",
			Help: "Show running subagents, or pause new ones", Run: c.agents, UiAction: slash.OpenView("agents")},
		{Name: "delegation", Usage: DelegationUsage, Help: "Choose where subagents run", Run: c.delegation, Values: c.places},
		{Name: "review", Usage: "[instructions]", Help: "Have a subagent review the work just discussed", Run: c.review},
		{Name: "steer", Aliases: []string{"s"}, Usage: "<message>", Help: "Steer the agent and its subagents at their next step", Run: c.steer},
		{Name: "busy", Usage: BusyUsage, Help: "Choose what happens to messages you send while the agent is replying", Run: c.busy},
		{Name: "queue", Aliases: []string{"q"}, Usage: QueueUsage, Help: "Queue a message for after the current reply, or manage queued messages",
			Run: c.queue, Steers: true, UiAction: slash.OpenView("queue")},
		// A gate is held to the grant AgentService.AddGate holds, since its shell command runs at every turn boundary without asking.
		{Name: "goal", Usage: GoalUsage, Help: "Set a persistent goal that runs until verified complete", Run: c.goal,
			Forms: goalForms(), UiAction: slash.OpenView("goals"), Who: []slash.Who{{Verbs: []string{"gate add"}, Grant: server.CanLower,
				Because: "adds a shell command that runs at every turn boundary without asking"}}},
		{Name: "subgoal", Usage: SubgoalUsage, Help: "Add or manage extra criteria on the active goal", Run: c.subgoal},
		{Name: "continue", Help: "Resume a reply interrupted when icebath stopped", Run: c.continueCut},
		{Name: "moa", Usage: MoaUsage, Help: "Send a message through a mixture of agents", Run: c.moa},
		{Name: "background", Aliases: []string{"bg"}, Usage: "<prompt>", Help: "Run a prompt in a separate session while you continue here",
			Run: c.background, Steers: true},
		{Name: "fast", Usage: FastUsage, Help: "Request faster response tier (at higher cost) in this session", Run: c.fast},
		{Name: "fallbacks", Usage: FallbacksUsage, Help: "Check that each fallback model is set up, and with --live that it answers",
			Run: c.fallbacks, ReadOnly: true},
		{Name: "btw", Usage: "<question>", Help: "Ask a side question about the session without interrupting it", Run: c.btw,
			Steers: true},
		{Name: "reload", Usage: ReloadUsage, Help: "Show the variables loaded from the profile .env, or reload what you name, such as mcp or skills",
			Run: c.reload, Values: c.reloads},
		{Name: "new", Aliases: []string{"reset", "clear"}, Usage: "[title]", Help: "End this session and start a new one in its place",
			Run: c.renew, Steers: true, Busy: slash.BusyStop},
		{Name: "plan", Usage: "[task]", Help: "Have the agent write a markdown plan without doing the work", Run: c.plan},
		{Name: "init", Usage: "[notes]", Help: "Analyze this project and write or update its AGENTS.md", Run: c.initFile},
	}
}

func (c commands) agents(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Agents(ctx, call.SessionID, call.Argument)
}

func (c commands) delegation(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Delegation(ctx, call.SessionID, call.Argument)
}

func (c commands) review(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Review(ctx, call.SessionID, call.Argument)
}

func (c commands) continueCut(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Continue(ctx, call.SessionID)
}

func (c commands) background(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Background(ctx, call.SessionID, call.Argument)
}

func (c commands) btw(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.SideQuestion(ctx, call.SessionID, call.Argument)
}

// reloadPrefix starts the name of every command that reloads one thing, such as reload-mcp. /reload runs such a command when it
// is given the rest of the name.
const reloadPrefix = "reload-"

// reloadable returns the commands that reload one thing, keyed by the word that names the thing after /reload.
func (c commands) reloadable(cfg *config.Config) map[string]slash.Command {
	out := map[string]slash.Command{}
	for _, command := range c.registry.Commands(cfg) {
		if what, ok := strings.CutPrefix(command.Name, reloadPrefix); ok && what != "" && command.Run != nil {
			out[what] = command
		}
	}
	return out
}

// reloads completes the word after /reload with the things that can be reloaded.
func (c commands) reloads(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) > 0 {
		return nil
	}
	found := c.reloadable(ask.Config)
	var out []slash.Value
	for _, what := range slices.Sorted(maps.Keys(found)) {
		out = append(out, slash.Value{Text: what, About: found[what].Help})
	}
	return out
}

// Handles /reload: alone it reports the variables loaded from the profile .env, and with a word such as mcp or skills it runs the
// command that reloads that thing, with the rest of the line as its argument.
func (c commands) reload(ctx context.Context, call *slash.Call) (string, error) {
	what, rest, _ := strings.Cut(strings.TrimSpace(call.Argument), " ")
	if what == "" {
		return c.agent.Reload(ctx, call.SessionID)
	}
	found := c.reloadable(call.Config)
	command, ok := found[strings.ToLower(what)]
	if !ok {
		names := slices.Sorted(maps.Keys(found))
		if len(names) == 0 {
			return "", errors.New("Usage: /reload. Nothing else can be reloaded here.")
		}
		return "", errors.New("Usage: /reload [" + strings.Join(names, "|") + "]. Alone it shows the variables loaded from the profile .env.")
	}
	if !command.Permitted(rest, call.Commands) {
		return "", errors.New("Only command admins can run /" + command.Name + " here.")
	}
	passed := *call
	passed.Argument = strings.TrimSpace(rest)
	return command.Run(ctx, &passed)
}

func (c commands) renew(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.RenewSession(ctx, call.SessionID, call.Argument)
}

func (c commands) plan(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Plan(ctx, call.SessionID, call.Argument)
}

func (c commands) initFile(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Init(ctx, call.SessionID, call.Argument)
}

func (c commands) steer(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.SteerMessage(ctx, call.SessionID, call.Argument)
}

// Usage strings shared between slash definitions and runtime usage errors.
const (
	ModelUsage      = "[model|reset] [--provider name] [--reasoning level] [--account name] [--global|--session|--once] [--refresh]"
	ReasoningUsage  = "[level|reset] [--model|--global]"
	ApprovalsUsage  = "[manual|smart|off|default] [--session] | [@profile] " + approvals.WordsUsage
	DelegationUsage = "[name] [now]"
	BusyUsage       = "[queue|steer|interrupt|status|reset]"
	ReloadUsage     = "[what]"
	FastUsage       = "[normal|fast|ultrafast|auto|cold|slow|on|off|toggle|status|reset] [--global]"
	MoaUsage        = "[<message> | list | use <name> | off | reset]"
	QueueUsage      = "[<message> | add <message> | list | edit N [message] | rm N | move A B | steer N | send | clear]"
	GoalUsage       = "[<text> | -- <text> | draft <text> | status | show | add <criterion> | remove <N|all> | subgoals | pause | resume | " +
		"clear | gate [list | add [--freeze <path>] <command> | rm N | clear] | wait <pid> [reason] | unwait]"
	SubgoalUsage    = "[<text> | -- <text> | add <criterion> | remove N | clear]"
	gateUsage       = "[list | add [--freeze <path>] <command> | rm N | clear]"
	FallbacksUsage  = "[--live]"
	RewindUsage     = "[N [new text] | clone N]"
	ReplayUsage     = "[N | last | list | all | load <path>]"
	ReplayDiffUsage = "<A> <B>"
	ImageUsage      = "<path> [pages]"
)

// goalForms returns the /goal forms that manage the extra criteria of the goal. Command permissions know them by the name of
// /subgoal, which does the same: a sender allowed /subgoal alone may use them, and a sender allowed /goal alone may not.
func goalForms() []slash.Form {
	return []slash.Form{
		{Key: "subgoal", Lead: "add", Usage: "add <criterion>", Help: "Add a criterion the goal must meet"},
		{Key: "subgoal", Lead: "remove", Usage: "remove <N|all>", Help: "Remove one criterion of the goal, or all of them"},
		{Key: "subgoal", Lead: "subgoals", Usage: "subgoals", Help: "List the criteria of the goal"},
	}
}

// Handles /busy: sets or shows what happens to messages sent while the agent is replying.
func (c commands) busy(ctx context.Context, call *slash.Call) (string, error) {
	switch word := strings.ToLower(strings.TrimSpace(call.Argument)); word {
	case "", "status":
		return c.agent.BusyNow(call.SessionID)
	case "reset":
		return c.agent.SetBusy(ctx, call.SessionID, "", true)
	case "queue", "steer", "interrupt":
		return c.agent.SetBusy(ctx, call.SessionID, word, false)
	}
	return "", errors.New("Usage: /busy " + BusyUsage)
}

// speedWord maps a /fast alias to its canonical speed tier name, and reports whether word is an alias.
func speedWord(word string) (string, bool) {
	switch word {
	case "normal", "off":
		return "normal", true
	case "fast", "on":
		return "fast", true
	case "ultrafast", "ultra":
		return "ultrafast", true
	case "auto", "cold", "slow":
		return word, true
	}
	return "", false
}

// Handles /fast: sets, toggles, or displays the speed tier for the session or profile.
func (c commands) fast(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(strings.ToLower(call.Argument))
	global := slices.Contains(words, "--global")
	words = slices.DeleteFunc(words, func(word string) bool { return word == "--global" })
	word := strs.First(words)
	set := c.agent.SetSpeed
	if global {
		set = c.agent.SetProfileSpeed
	}
	speed, known := speedWord(word)
	switch {
	case len(words) > 1:
	case word == "" && c.agent.Picks(ctx) && !global:
		return c.agent.PickSpeed(ctx, call.SessionID)
	case word == "" || word == "status":
		return c.agent.SpeedNow(call.SessionID)
	case word == "reset":
		return set(ctx, call.SessionID, "", true)
	case word == "toggle":
		return c.agent.ToggleSpeed(ctx, call.SessionID, global)
	case known:
		return set(ctx, call.SessionID, speed, false)
	}
	return "", errors.New("Usage: /fast " + FastUsage)
}

// Handles /moa: lists, selects, disables, or resets the session's mixture of agents, or sends a prompt through the default mixture.
func (c commands) moa(ctx context.Context, call *slash.Call) (string, error) {
	argument := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(argument, " ")
	switch verb := strings.ToLower(head); {
	case argument == "" || verb == "list" && rest == "":
		return c.agent.Mixtures(call.SessionID)
	case verb == "use" && strings.TrimSpace(rest) != "":
		return c.agent.SetMixture(ctx, call.SessionID, rest, false)
	case verb == "off" && rest == "":
		return c.agent.SetMixture(ctx, call.SessionID, "", false)
	case verb == "reset" && rest == "":
		return c.agent.SetMixture(ctx, call.SessionID, "", true)
	}
	return c.agent.MixtureMessage(ctx, call.SessionID, argument)
}

func (c commands) usage(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Usage(ctx, call.SessionID, call.Argument)
}

// Handles /personality: sets the profile personality, lists options, or opens a chat picker.
func (c commands) personality(ctx context.Context, call *slash.Call) (string, error) {
	if c.agent.Picks(ctx) && strings.TrimSpace(call.Argument) == "" {
		return c.agent.PickPersonality(ctx, call.SessionID)
	}
	return c.agent.Personality(ctx, call.SessionID, call.Argument)
}

func (c commands) profile(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Profile(ctx, call.SessionID, call.Argument)
}

// Resolves command to a name or alias allowed on the chat platform, or false if none is permitted.
func runnable(command slash.Command, named []string) (slash.Command, bool) {
	if named == nil {
		return command, true
	}
	for _, name := range append([]string{command.Name}, command.Aliases...) {
		if slices.Contains(named, strings.ToLower(name)) {
			command.Name = name
			return command, true
		}
	}
	return command, false
}

func (c commands) help(ctx context.Context, call *slash.Call) (string, error) {
	filter := strings.TrimSpace(call.Argument)
	var out strings.Builder
	line := func(command slash.Command) string {
		usage := strings.TrimSpace("/" + command.Name + " " + command.Usage)
		return fmt.Sprintf("- `%s` %s\n", usage, command.Help)
	}
	var core, skills []slash.Command
	// Client-handled commands take precedence and retain their names over server commands.
	own := func(name string) bool {
		return slices.ContainsFunc(call.Answered, func(answered slash.Command) bool { return answered.Name == name })
	}
	listed := slices.Clone(call.Answered)
	for _, command := range c.registry.Commands(call.Config) {
		// Only the commands this caller is offered are listed, by the rule that decides what it can run.
		if !own(command.Name) && command.Shown(call.Config, call.From(ctx), call.Cwd) {
			command.Aliases = slices.DeleteFunc(slices.Clone(command.Aliases), own)
			listed = append(listed, command)
		}
	}
	for _, command := range listed {
		// Filter to commands permitted on this chat platform. A sender who holds only a form of a command sees that form, and the
		// usage never shows a form the sender has no name for.
		shown, ok := runnable(command, call.Commands)
		if usage, _, granted := command.Granted(call.Commands); granted {
			shown.Usage, ok = usage, true
		}
		switch {
		case !ok:
		case shown.Skill:
			skills = append(skills, shown)
		default:
			core = append(core, shown)
		}
	}
	switch {
	case strings.EqualFold(filter, "skills"):
		if len(skills) == 0 && call.Commands != nil {
			return "No skill commands are available here.", nil
		}
		if len(skills) == 0 {
			return "No skill defines a command yet. Skills added via /skills can define commands.", nil
		}
		fmt.Fprintf(&out, "**%s**\n\n", strs.Count(len(skills), "skill command"))
		for _, command := range skills {
			out.WriteString(line(command))
		}
		return out.String(), nil
	case filter != "":
		for _, command := range append(core, skills...) {
			if text := line(command); strings.Contains(text, filter) {
				out.WriteString(text)
			}
		}
		if out.Len() == 0 {
			return "No command matches “" + filter + "”. Type /help to list all commands.", nil
		}
		return out.String(), nil
	}
	for _, command := range core {
		out.WriteString(line(command))
	}
	if len(skills) > 0 {
		fmt.Fprintf(&out, "\n**%s**\n\n", strs.Count(len(skills), "skill command"))
		for _, command := range skills {
			out.WriteString(line(command))
		}
	}
	return out.String(), nil
}

func (c commands) title(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Title(call.SessionID, call.Argument)
}

func (c commands) retry(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.agent.Retry(ctx, call.SessionID)
}

func (c commands) undo(ctx context.Context, call *slash.Call) (string, error) {
	count := 1
	if arg := strings.TrimSpace(call.Argument); arg != "" {
		var err error
		if count, err = strconv.Atoi(arg); err != nil || count < 1 {
			return "", errors.New("Usage: /undo [n]")
		}
	}
	// Nothing is asked while there is nothing to undo: the confirmation is about a change that can happen.
	if err := c.agent.Undoable(call.SessionID, count); err != nil {
		return "", err
	}
	detail := "This removes your last message and the agent's reply."
	if count != 1 {
		detail = fmt.Sprintf("This removes your last %s and the agent's replies.", strs.Count(count, "message"))
	}
	ok, note, err := c.agent.Confirm(ctx, call.SessionID, "undo", detail)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return note, nil
	}
	hint, err := c.agent.Undo(call.SessionID, count)
	if err != nil {
		return "", err
	}
	removed := "Removed your last message and its reply."
	if count != 1 {
		removed = fmt.Sprintf("Removed your last %s and their replies.", strs.Count(count, "message"))
	}
	if hint != "" {
		removed += "\n\n" + hint
	}
	return removed + note, nil
}

// scopeOf maps an /approve scope keyword to its approval scope, or to "" when word is not a scope keyword.
func scopeOf(word string) string {
	switch word {
	case "always", "permanent", "permanently":
		return approvals.Always
	case "session", "ses":
		return approvals.Session
	}
	return ""
}

func (c commands) approve(ctx context.Context, call *slash.Call) (string, error) {
	answer := approvals.Answer{Choice: approvals.Once}
	for _, word := range strings.Fields(strings.ToLower(call.Argument)) {
		switch scope := scopeOf(word); {
		case word == "all":
			answer.All = true
		case scope == approvals.Always || scope == approvals.Session && answer.Choice != approvals.Always:
			answer.Choice = scope
		}
	}
	count, err := c.agent.Approve(ctx, call.SessionID, answer)
	if err != nil {
		return "", err
	}
	scope := map[string]string{approvals.Once: " The agent continues.", approvals.Session: " Matching commands will run without prompting for this session.",
		approvals.Always: " Matching commands will run without prompting permanently."}[answer.Choice]
	if count == 1 {
		return "Command approved." + scope, nil
	}
	return strs.Count(count, "command") + " approved." + scope, nil
}

func (c commands) deny(_ context.Context, call *slash.Call) (string, error) {
	reason := strings.TrimSpace(call.Argument)
	words := strings.Fields(reason)
	all := len(words) > 0 && strings.ToLower(words[0]) == "all"
	if all {
		reason = strings.TrimSpace(reason[len(words[0]):])
	}
	count, err := c.agent.Deny(call.SessionID, approvals.Answer{All: all, Reason: reason})
	switch {
	case err != nil:
		return "", err
	case count == 1 && reason != "":
		return "Command denied. Reason given to the agent: “" + reason + "”.", nil
	case reason != "":
		return strs.Count(count, "command") + " denied. Reason given to the agent: “" + reason + "”.", nil
	case count == 1:
		return "Command denied.", nil
	}
	return strs.Count(count, "command") + " denied.", nil
}

func (c commands) yolo(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Yolo(ctx, call.SessionID)
}

func (c commands) status(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Status(call.SessionID, tools.Local(call.Platform))
}

// Handles /reasoning: sets, displays, or resets reasoning effort for the session, the current model, or the whole profile.
func (c commands) reasoning(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(strings.ToLower(call.Argument))
	model, global := slices.Contains(words, "--model"), slices.Contains(words, "--global")
	words = slices.DeleteFunc(words, func(word string) bool { return word == "--model" || word == "--global" })
	word := strs.First(words)
	switch {
	case len(words) > 1 || model && global:
		return "", errors.New("Usage: /reasoning " + ReasoningUsage)
	case global && word == "":
		return "", errors.New("Usage: /reasoning <level|reset> --global sets the effort new sessions of the profile start with.")
	case global && word == "reset":
		return c.agent.SetProfileEffort(ctx, call.SessionID, "", true)
	case global:
		return c.agent.SetProfileEffort(ctx, call.SessionID, word, false)
	case word == "" && c.agent.Picks(ctx):
		return c.agent.PickEffort(ctx, call.SessionID)
	case word == "":
		return c.agent.EffortNow(call.SessionID)
	case word == "reset" && model:
		return c.agent.SetModelEffort(ctx, call.SessionID, "", true)
	case word == "reset":
		return c.agent.SetEffort(ctx, call.SessionID, "", true)
	case model:
		return c.agent.SetModelEffort(ctx, call.SessionID, word, false)
	default:
		return c.agent.SetEffort(ctx, call.SessionID, word, false)
	}
}

func (c commands) approvals(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Approvals(ctx, call.SessionID, call.Argument)
}

func (c commands) diff(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Diff(ctx, call.SessionID, call.Argument)
}

// Handles /version: reports the icebath version, install method, and update status.
func (c commands) version(context.Context, *slash.Call) (string, error) {
	return strings.Join(update.Version(), "\n"), nil
}

// Handles /model: switches model, provider, reasoning effort, or account, or shows the current model and choices.
func (c commands) model(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) {
		return "Usage: /model " + ModelUsage, nil
	}
	given, err := slash.Parse("model", "", ModelUsage, slash.Options{Flags: "refresh global session once", Values: "provider reasoning account"},
		call.Argument, words)
	if err == nil && len(given.Words) > 1 {
		err = given.Wrong("Specify a single model, or 'reset' to use the profile's default model.")
	}
	if err != nil {
		return slash.Answered("", err)
	}
	model, reset := strs.First(given.Words), false
	if model == "reset" {
		model, reset = "", true
	}
	provider, effort, account, refresh := given.Value("provider"), given.Value("reasoning"), given.Value("account"), given.Has("refresh")
	global, session, once := given.Has("global"), given.Has("session"), given.Has("once")
	picking := model != "" || provider != "" && account == ""
	if reset && (provider != "" || effort != "" || account != "" || global || session || once) {
		return slash.Answered("", given.Wrong("/model reset accepts no other arguments. It clears this session's model override so the session "+
			"uses the default model again."))
	}
	// Determine switch scope (--global, --session, --once, or profile default).
	to, err := reach.Of(global, session, once, picking, "")
	if err != nil {
		return slash.Answered("", given.Wrong(err.Error()))
	}
	if refresh {
		if err := c.agent.RefreshModels(ctx, call.SessionID); err != nil {
			return "", err
		}
	}
	var said []string
	switch {
	case reset:
		note, err := c.agent.SetModel(ctx, call.SessionID, "", "", true)
		if err != nil {
			return "", err
		}
		said = append(said, note)
	case picking:
		// Apply reasoning effort together with the model switch scope.
		note, err := c.agent.SwitchModel(ctx, call.SessionID, provider, model, effort, to)
		if err != nil {
			return "", err
		}
		said, effort = append(said, note), ""
	}
	if effort != "" {
		note, err := c.agent.SetEffort(ctx, call.SessionID, effort, false)
		if err != nil {
			return "", err
		}
		said = append(said, note)
	}
	if account != "" {
		held, err := c.agent.SetAccount(ctx, call.SessionID, provider, account, "", false, false)
		if err != nil {
			return "", err
		}
		said = append(said, held.GetSaid())
	}
	switch {
	case len(said) == 0 && c.agent.Picks(ctx):
		return c.agent.PickModel(ctx, call.SessionID)
	case len(said) == 0:
		return c.agent.ModelNow(ctx, call.SessionID)
	}
	return strings.Join(said, " "), nil
}

func (c commands) compress(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Compact(ctx, call.SessionID, call.Argument)
}

func (c commands) context(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Context(ctx, call.SessionID, call.Argument)
}
