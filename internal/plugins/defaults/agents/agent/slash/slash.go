package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/update"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type Agent interface {
	Title(sessionID, title string) (string, error)
	Retry(sessionID string) error
	Undo(sessionID string, count int) (string, error)
	Approve(sessionID string, answer approvals.Answer) (int, error)
	Deny(sessionID string, answer approvals.Answer) (int, error)
	Yolo(sessionID string) (string, error)
	Confirm(ctx context.Context, sessionID, command, detail string) (bool, string, error)
	SetModel(ctx context.Context, sessionID, provider, model string, clear bool) (string, error)
	// Switches the session's model with the effort that comes with it as far as the reach says: session, global or once, the profile's
	// default reach for none
	SwitchModel(ctx context.Context, sessionID, provider, model, effort, reach string) (string, error)
	SetEffort(ctx context.Context, sessionID, effort string, clear bool) (string, error)
	// Sets how hard the model the session runs on thinks in every session of the profile, or with clear lets it think as the profile does
	SetModelEffort(ctx context.Context, sessionID, effort string, clear bool) (string, error)
	SetBusy(ctx context.Context, sessionID, mode string, clear bool) (string, error)
	SetAccount(ctx context.Context, sessionID, provider, account, onExhausted string, retry, clear bool) (*agentv1.SetAccountResponse, error)
	ModelNow(ctx context.Context, sessionID string) (string, error)
	EffortNow(sessionID string) (string, error)
	// Ask the person in a chat app to pick the model, the effort, the speed or the personality, each as a question of the session the
	// pick of which sets it; what the command typed bare says elsewhere where a question waits already
	PickModel(ctx context.Context, sessionID string) (string, error)
	PickEffort(ctx context.Context, sessionID string) (string, error)
	PickSpeed(ctx context.Context, sessionID string) (string, error)
	PickPersonality(ctx context.Context, sessionID string) (string, error)
	BusyNow(sessionID string) (string, error)
	Status(sessionID string) (string, error)
	Approvals(sessionID, argument string) (string, error)
	Profile(sessionID, name string) (string, error)
	Diff(ctx context.Context, sessionID, argument string) (string, error)
	Personality(sessionID, name string) (string, error)
	Usage(ctx context.Context, sessionID, argument string) (string, error)
	RefreshModels(ctx context.Context, sessionID string) error
	Compact(ctx context.Context, sessionID, argument string) (string, error)
	Context(ctx context.Context, sessionID, argument string) (string, error)
	Agents(ctx context.Context, sessionID, argument string) (string, error)
	Delegation(sessionID, argument string) (string, error)
	// Values a hole of the agent's commands takes, by the kind asked: delegation, model, provider or account (server.Choice*)
	Choices(ctx context.Context, cfg *config.Config, sessionID, kind string) []slash.Value
	Review(ctx context.Context, sessionID, instructions string) (string, error)
	SteerMessage(ctx context.Context, sessionID, text string) (string, error)
	QueueMessage(ctx context.Context, sessionID, text string) (string, error)
	QueueList(sessionID string) (string, error)
	EditQueued(ctx context.Context, sessionID string, n int, text string) (string, error)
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
	// Sets the speed of new sessions of the session's profile and of every session keeping none of its own, or with clear normal speed again
	SetProfileSpeed(ctx context.Context, sessionID, speed string, clear bool) (string, error)
	// Switches the session's speed, or with global the profile's, to fast, or to normal from fast or ultrafast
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
	AddGate(ctx context.Context, sessionID, command string) (string, *agentv1.Goal, error)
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
	// The quick commands of the profile of the settings, each a command of the person's own
	Quicks(cfg *config.Config) []slash.Command
}

type commands struct {
	registry *slash.Registry
	agent    Agent
}

// The quick commands of each profile, which the registry ranks after every other command so none of them shadows one
type quicks struct {
	agent Agent
}

func (q quicks) Commands(cfg *config.Config) []slash.Command {
	return q.agent.Quicks(cfg)
}

func Register(registry *slash.Registry, agent Agent) {
	registry.Register(commands{registry: registry, agent: agent})
	registry.Register(quicks{agent: agent})
	// The paths the holes of every command's usage that name one take, from the folder the session works in (values.go)
	registry.Register(paths{})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "help", Usage: "[skills|filter]", Help: "List the commands, or only the matching ones", Run: c.help},
		{Name: "title", Usage: "[title]", Help: "Show or set the title of the session", Run: c.title},
		{Name: "retry", Help: "Send your last message again for a new reply", Run: c.retry, Steers: true},
		{Name: "undo", Usage: "[n]", Help: "Take back your last n messages and their replies", Run: c.undo, Steers: true},
		{Name: "approve", Usage: "[session|always] [all]", Help: "Allow the risky command that is waiting", Run: c.approve, Steers: true},
		{Name: "deny", Usage: "[all] [reason]", Help: "Refuse the risky command that is waiting", Run: c.deny, Steers: true},
		{Name: "yolo", Help: "Skip approvals in this session, or ask again", Run: c.yolo},
		{Name: "status", Help: "Show the state of this session; /system shows the whole install", Run: c.status},
		{Name: "reasoning", Usage: ReasoningUsage, Help: "Set how hard the model thinks in this session, or this model in every session",
			Run: c.reasoning, Values: c.efforts},
		{Name: "approvals", Usage: "[manual|smart|off] [--session]", Help: "Choose when the agent asks before risky commands", Run: c.approvals},
		{Name: "diff", Usage: "[staged|all|session] [--stat] [path...]",
			Help: "Show the git changes in this folder", Run: c.diff},
		{Name: "version", Aliases: []string{"v"}, Help: "Show the icebath version", Run: c.version},
		{Name: "profile", Usage: "[name]", Help: "Show or switch the profile of this session", Run: c.profile, Values: profiles},
		{Name: "model", Usage: ModelUsage, Help: "Switch the model of this session", Run: c.model, Values: c.models},
		{Name: "personality", Usage: "[name|none]", Help: "Choose the personality the agent speaks with", Run: c.personality,
			Values: personalities},
		{Name: "usage", Usage: "[reset [--force]]", Help: "Show tokens used and the limits of your account", Run: c.usage},
		{Name: "compress", Aliases: []string{"compact"}, Usage: "[here [N] | focus topic] [--preview] [--aggressive]",
			Help: "Summarize older messages to make room", Run: c.compress},
		{Name: "context", Aliases: []string{"ctx"}, Usage: "[all]",
			Help: "Show what fills the model's context window", Run: c.context},
		{Name: "agents", Aliases: []string{"tasks"}, Usage: "[pause|resume|status]",
			Help: "Show running subagents, or pause new ones", Run: c.agents},
		{Name: "delegation", Usage: "[name]", Help: "Choose where subagents run", Run: c.delegation, Values: c.places},
		{Name: "review", Usage: "[instructions]", Help: "Have a subagent review the work just discussed", Run: c.review},
		{Name: "steer", Aliases: []string{"s"}, Usage: "<message>", Help: "Tell the agent and its subagents something at their next step", Run: c.steer},
		{Name: "busy", Usage: BusyUsage, Help: "Choose what enter does in this session while the agent replies", Run: c.busy},
		{Name: "queue", Aliases: []string{"q"}, Usage: QueueUsage, Help: "Queue a message for after the current reply, or change the waiting ones",
			Run: c.queue, Steers: true},
		{Name: "goal", Usage: GoalUsage, Help: "Set a goal the agent works toward until a judge finds it done", Run: c.goal},
		{Name: "subgoal", Usage: SubgoalUsage, Help: "Add or manage extra criteria on the active goal", Run: c.subgoal},
		{Name: "continue", Help: "Pick up a reply that was cut off when icebath stopped", Run: c.continueCut},
		{Name: "moa", Usage: MoaUsage, Help: "Send a message through a mixture of agents", Run: c.moa},
		{Name: "background", Aliases: []string{"bg"}, Usage: "<prompt>", Help: "Run a prompt in a session of its own while you go on here",
			Run: c.background, Steers: true},
		{Name: "fast", Usage: FastUsage, Help: "Ask the model to answer faster, at a higher price, in this session", Run: c.fast},
		{Name: "btw", Usage: "<question>", Help: "Ask a side question about the session without interrupting it", Run: c.btw,
			Steers: true},
		{Name: "reload", Help: "Show what the profile's .env sets now", Run: c.reload},
		{Name: "plan", Usage: "[task]", Help: "Have the agent write a markdown plan without doing the work", Run: c.plan},
		{Name: "init", Usage: "[notes]", Help: "Have the agent study this project and write or update its AGENTS.md", Run: c.initFile},
	}
}

func (c commands) agents(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Agents(ctx, call.SessionID, call.Argument)
}

func (c commands) delegation(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Delegation(call.SessionID, call.Argument)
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

func (c commands) reload(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Reload(ctx, call.SessionID)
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

// Words the commands take, the same the slash list shows and the session's own commands of the same names show
const (
	ModelUsage     = "[model|reset] [--provider name] [--reasoning level] [--account name] [--global|--session|--once] [--refresh]"
	ReasoningUsage = "[level|reset] [--model]"
	BusyUsage      = "[queue|steer|interrupt|status|reset]"
	FastUsage      = "[normal|fast|ultrafast|auto|cold|slow|on|off|toggle|status|reset] [--global]"
	MoaUsage       = "[<message> | list | use <name> | off | reset]"
	QueueUsage     = "[<message> | add <message> | list | edit N <message> | rm N | move A B | steer N | send | clear]"
	GoalUsage      = "[<text> | -- <text> | draft <text> | status | show | pause | resume | clear | gate [list | add <command> | rm N | clear] | " +
		"wait <pid> [reason] | unwait]"
	SubgoalUsage = "[<text> | remove N | clear]"
	gateUsage    = "[list | add <command> | rm N | clear]"
)

// Sets what enter does in the session while the agent works, as the row of This session does, or says what it does now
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

// Words /fast takes for a speed, as the speeds they stand for: on and off for fast and normal, ultra for ultrafast
var speedWords = map[string]string{"normal": "normal", "off": "normal", "fast": "fast", "on": "fast", "ultrafast": "ultrafast",
	"ultra": "ultrafast", "auto": "auto", "cold": "cold", "slow": "slow"}

// Sets how fast the session's model is asked to answer, as the row of This session does, toggle switching between fast and normal; with
// --global the speed of new sessions of the profile, as Speed keeps it. Or says how fast it runs now; typed bare in a chat app it asks the
// person to pick the speed
func (c commands) fast(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(strings.ToLower(call.Argument))
	global := slices.Contains(words, "--global")
	words = slices.DeleteFunc(words, func(word string) bool { return word == "--global" })
	word := strs.First(words)
	set := c.agent.SetSpeed
	if global {
		set = c.agent.SetProfileSpeed
	}
	speed, known := speedWords[word]
	switch {
	case len(words) > 1:
	case word == "" && call.Picks && !global:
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

// /moa: list names the mixtures, use sends every reply of this session through one as the row of This session does, off sends them through
// none, reset takes the mixture of new sessions again, and anything else is one message sent through the default mixture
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

// Sets the personality every session of the profile speaks with, or lists them; typed bare in a chat app it asks the person to pick one
func (c commands) personality(ctx context.Context, call *slash.Call) (string, error) {
	if call.Picks && strings.TrimSpace(call.Argument) == "" {
		return c.agent.PickPersonality(ctx, call.SessionID)
	}
	return c.agent.Personality(call.SessionID, call.Argument)
}

func (c commands) profile(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Profile(call.SessionID, call.Argument)
}

// Skill commands /help lists before it points at /help skills for the rest
const listedSkills = 10

// The command as a person may run it where a chat app limits their commands to those named: by its name, else by the first of its
// aliases named, false when they may run it by none. With no names they may run every command by its name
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

func (c commands) help(_ context.Context, call *slash.Call) (string, error) {
	filter := strings.TrimSpace(call.Argument)
	var out strings.Builder
	line := func(command slash.Command) string {
		usage := strings.TrimSpace("/" + command.Name + " " + command.Usage)
		return fmt.Sprintf("- `%s` %s\n", usage, command.Help)
	}
	var core, skills []slash.Command
	// The commands the place it was typed in answers itself come first and keep their names over the server's, as that place answers them
	// before the server is asked
	own := func(name string) bool {
		return slices.ContainsFunc(call.Answered, func(answered slash.Command) bool { return answered.Name == name })
	}
	listed := slices.Clone(call.Answered)
	for _, command := range c.registry.Commands(call.Config) {
		// A command of a project is one of the sessions working in it alone
		if !own(command.Name) && command.Of(call.Cwd) {
			command.Aliases = slices.DeleteFunc(slices.Clone(command.Aliases), own)
			listed = append(listed, command)
		}
	}
	for _, command := range listed {
		// A person whose commands a chat app limits is shown those they may run there alone
		shown, ok := runnable(command, call.Commands)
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
			return "None of the commands you may run here is a skill's.", nil
		}
		if len(skills) == 0 {
			return "No skill brings a command yet. Skills you add in /skills can bring their own.", nil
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
			return "No command matches “" + filter + "”. Type /help to list them all.", nil
		}
		return out.String(), nil
	}
	for _, command := range core {
		out.WriteString(line(command))
	}
	if len(skills) > 0 {
		fmt.Fprintf(&out, "\n**%s**\n\n", strs.Count(len(skills), "skill command"))
		for _, command := range skills[:min(listedSkills, len(skills))] {
			out.WriteString(line(command))
		}
		if len(skills) > listedSkills {
			fmt.Fprintf(&out, "\n%s more. Type /help skills to see them all.\n", strs.Number(float64(len(skills)-listedSkills)))
		}
	}
	return out.String(), nil
}

func (c commands) title(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Title(call.SessionID, call.Argument)
}

func (c commands) retry(_ context.Context, call *slash.Call) (string, error) {
	return "", c.agent.Retry(call.SessionID)
}

func (c commands) undo(ctx context.Context, call *slash.Call) (string, error) {
	count := 1
	if call.Argument != "" {
		var err error
		if count, err = strconv.Atoi(call.Argument); err != nil || count < 1 {
			return "", errors.New("Usage: /undo [n]")
		}
	}
	detail := "This takes back your last message and the agent's reply to it."
	if count != 1 {
		detail = fmt.Sprintf("This takes back your last %s and the agent's replies to them.", strs.Count(count, "message"))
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
	removed := "Took back your last message and the reply to it."
	if count != 1 {
		removed = fmt.Sprintf("Took back your last %s and the replies to them.", strs.Count(count, "message"))
	}
	if hint != "" {
		removed += "\n\n" + hint
	}
	return removed + note, nil
}

// Words /approve takes and the answer each one gives
var scopes = map[string]string{"always": approvals.Always, "permanent": approvals.Always, "permanently": approvals.Always, "session": approvals.Session,
	"ses": approvals.Session}

func (c commands) approve(_ context.Context, call *slash.Call) (string, error) {
	answer := approvals.Answer{Choice: approvals.Once}
	for _, word := range strings.Fields(strings.ToLower(call.Argument)) {
		switch scope := scopes[word]; {
		case word == "all":
			answer.All = true
		case scope == approvals.Always || scope == approvals.Session && answer.Choice != approvals.Always:
			answer.Choice = scope
		}
	}
	count, err := c.agent.Approve(call.SessionID, answer)
	if err != nil {
		return "", err
	}
	scope := map[string]string{approvals.Once: " The agent goes on.", approvals.Session: " Commands like it run without asking for the rest of this session.",
		approvals.Always: " Commands like it run without asking from now on."}[answer.Choice]
	if count == 1 {
		return "✓ Command approved." + scope, nil
	}
	return "✓ " + strs.Count(count, "command") + " approved." + scope, nil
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
		return "✗ Command refused. The agent was told why: “" + reason + "”.", nil
	case reason != "":
		return "✗ " + strs.Count(count, "command") + " refused. The agent was told why: “" + reason + "”.", nil
	case count == 1:
		return "✗ Command refused.", nil
	}
	return "✗ " + strs.Count(count, "command") + " refused.", nil
}

func (c commands) yolo(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Yolo(call.SessionID)
}

func (c commands) status(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Status(call.SessionID)
}

// Sets how hard the session's model thinks, as the row of This session does, or with --model how hard the model in use thinks in every
// session of the profile, as the row Effort of this model does; or says how hard it thinks now. Typed bare in a chat app it asks the person to pick
// the effort
func (c commands) reasoning(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(strings.ToLower(call.Argument))
	model := slices.Contains(words, "--model")
	words = slices.DeleteFunc(words, func(word string) bool { return word == "--model" })
	word := strs.First(words)
	switch {
	case len(words) > 1:
		return "", errors.New("Usage: /reasoning " + ReasoningUsage)
	case word == "" && call.Picks:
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

func (c commands) approvals(_ context.Context, call *slash.Call) (string, error) {
	return c.agent.Approvals(call.SessionID, call.Argument)
}

func (c commands) diff(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Diff(ctx, call.SessionID, call.Argument)
}

// The build of icebath, how it came onto this computer and what the last look for a newer version found
func (c commands) version(context.Context, *slash.Call) (string, error) {
	return strings.Join(update.Version(), "\n"), nil
}

// Switches the session's model, its effort and its account, as the rows of This session do, each saying what it did; or says the model it
// uses now and the models its provider offers, which a chat app asks the person to pick from instead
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
		err = given.Wrong("Name one model, or reset for the model of the profile.")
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
		return slash.Answered("", given.Wrong("/model reset takes nothing else: it lets go of this session's own model, so the model of new "+
			"sessions answers again."))
	}
	// How far the pick reaches: --global, --session or --once, else as Save model switches says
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
		// The effort comes with the pick, as far as it reaches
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
	case len(said) == 0 && call.Picks:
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
