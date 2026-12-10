package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// One event a hook or a webhook hears of: its name in the settings file, what a user calls it, what a hook of it does, and the heading it
// is listed under
type Point struct {
	Name, Title, About, Group string
}

// Headings the events are listed under, in the order they show
const (
	GroupTools    = "Tools"
	GroupReplies  = "Replies"
	GroupSessions = "Sessions"
	GroupAsking   = "Commands and questions"
	GroupHelpers  = "Subagents and skills"
	GroupRequests = "Model requests"
	GroupChat     = "Chat apps"
	GroupBoard    = "Task board"
)

// Events hooks and webhooks hear of under their headings, in the order a user is shown them, those hooks are set on most first
var Points = []Point{
	{hooks.PreToolCall, "Before tool call", "Can block, modify or request approval for a tool call", GroupTools},
	{hooks.PostToolCall, "After tool call", "Receives each tool call's result", GroupTools},
	{hooks.TransformToolResult, "Tool results", "Can modify tool results before the model reads them", GroupTools},
	{hooks.TransformTerminalOutput, "Command output", "Can modify terminal output before the model reads it", GroupTools},
	{hooks.PreLLMCall, "Before reply", "Can reject a message or add context for the agent", GroupReplies},
	{hooks.TransformLLMOutput, "Final answer", "Can rewrite the agent's final answer", GroupReplies},
	{hooks.PostLLMCall, "Reply completed", "Runs after the agent answers your message", GroupReplies},
	{hooks.SessionEnd, "Reply ended", "Runs when a reply ends, including failures and cancellations", GroupReplies},
	{hooks.PreVerify, "Before verification", "Can ask the agent to verify its code changes", GroupReplies},
	{hooks.InterimMessage, "Progress message", "Receives agent messages between tool calls", GroupReplies},
	{hooks.StreamStart, "Stream started", "Runs when a reply begins to stream", GroupReplies},
	{hooks.StreamDelta, "Stream update", "Receives each chunk of a streaming reply", GroupReplies},
	{hooks.StreamEnd, "Stream ended", "Runs when a reply stops streaming", GroupReplies},
	{hooks.AgentLoopStopped, "Reply stopped", "Receives the reason for an interrupted reply", GroupReplies},
	{hooks.SessionStart, "Session started", "Runs when a session starts", GroupSessions},
	{hooks.SessionFinalize, "Session closed", "Runs when a session permanently closes", GroupSessions},
	{hooks.SessionReset, "Session reset", "Runs when a window switches to a new session", GroupSessions},
	{hooks.SessionMove, "Session moved", "Runs when a session changes its working folder", GroupSessions},
	{hooks.SessionDelete, "Sessions deleted", "Runs when sessions are deleted", GroupSessions},
	{hooks.PostCompaction, "Session summarized", "Runs after session compaction", GroupSessions},
	{hooks.CompactionMarked, "Compaction recorded", "Receives a record of each attempt to compact a session", GroupSessions},
	{hooks.PreCommand, "Before command", "Can reject, answer or modify a slash command", GroupAsking},
	{hooks.PreApprovalRequest, "Before approval", "Runs before the agent asks you to approve something", GroupAsking},
	{hooks.PostApprovalResponse, "Approval resolved", "Runs when an approval request is accepted, denied or times out", GroupAsking},
	{hooks.HumanInputRequest, "Input requested", "Runs when the agent requests approval, an answer or a password", GroupAsking},
	{hooks.HumanInputResolved, "Input resolved", "Receives the outcome of an input request", GroupAsking},
	{hooks.SubagentStart, "Subagent started", "Runs when a subagent starts a task", GroupHelpers},
	{hooks.SubagentProgress, "Subagent progress", "Runs each time a subagent starts a tool call", GroupHelpers},
	{hooks.SubagentStop, "Subagent finished", "Runs when a subagent finishes its task", GroupHelpers},
	{hooks.SkillLifecycle, "Skill used or changed", "Runs when a skill is loaded, read, changed or installed", GroupHelpers},
	{hooks.PreAPIRequest, "Before model request", "Runs before each request goes to the provider", GroupRequests},
	{hooks.PostAPIRequest, "After model request", "Receives each provider response", GroupRequests},
	{hooks.APIRequestError, "Model request failed", "Runs when a provider request fails", GroupRequests},
	{hooks.PreAuxiliaryCall, "Before helper request", "Runs before each helper model request", GroupRequests},
	{hooks.PostAuxiliaryCall, "After helper request", "Receives each helper model response or error", GroupRequests},
	{hooks.PreTranscription, "Before transcription", "Can set the transcription model, language and prompt", GroupRequests},
	{hooks.AccountExhausted, "Account exhausted", "Runs when a provider account reaches a limit or is rejected", GroupRequests},
	{hooks.CronIncident, "Job incident", "Runs when a scheduled job incident opens, sends a notification or closes", GroupRequests},
	{hooks.GatewayStartup, "Chat apps started", "Runs when this profile's chat apps start connecting", GroupChat},
	{hooks.PreGatewayDispatch, "Message received", "Receives incoming chat messages before processing", GroupChat},
	{hooks.PostGatewayAdmission, "Message accepted", "Receives chat messages after access checks pass", GroupChat},
	{hooks.GatewayPlatformEvent, "Chat app events", "Receives chat app events", GroupChat},
	{hooks.RoomMemberActivity, "Room activity", "Receives room member activity", GroupChat},
	{hooks.KanbanTaskClaimed, "Task claimed", "Runs when a board task is claimed", GroupBoard},
	{hooks.KanbanTaskCompleted, "Task completed", "Runs when a board task completes", GroupBoard},
	{hooks.KanbanTaskBlocked, "Task blocked", "Runs when a board task is blocked", GroupBoard},
	{hooks.KanbanTaskUpdated, "Task updated", "Runs when a board task changes", GroupBoard},
	{hooks.KanbanWorkerSpawned, "Worker started", "Runs when a board worker starts", GroupBoard},
	{hooks.KanbanWorkerExited, "Worker exited", "Runs when a board worker exits", GroupBoard},
	{hooks.KanbanWorkerStaleClaim, "Worker stalled", "Runs when a worker holds a task too long", GroupBoard},
	{hooks.KanbanDispatchTick, "Task dispatch", "Runs on each task dispatch cycle", GroupBoard},
}

// The event of the name as a user reads it, the name itself as its title for one icebath does not know
func PointOf(name string) Point {
	for _, point := range Points {
		if point.Name == name {
			return point
		}
	}
	return Point{Name: name, Title: name}
}

// Place of the event among the events as they are listed, those not listed last
func Place(name string) int {
	for i, point := range Points {
		if point.Name == name {
			return i
		}
	}
	return len(Points)
}

// The events as the values a list of them is ticked from
func pointOptions() []config.Option {
	options := make([]config.Option, len(Points))
	for i, point := range Points {
		options[i] = config.Option{Value: point.Name, Title: point.Title, About: point.About}
	}
	return options
}
