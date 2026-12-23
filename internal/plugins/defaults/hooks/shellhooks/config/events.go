package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// Point describes a hook or webhook event, its display title, and its group heading.
type Point struct {
	Name, Title, About, Group string
}

// Group headings for the event list.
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

// Points lists supported hook and webhook events in display order.
var Points = []Point{
	{hooks.PreToolCall, "Before tool call", "Can block, modify or request approval for a tool call", GroupTools},
	{hooks.PostToolCall, "After tool call", "Receives each tool call's result", GroupTools},
	{hooks.TransformToolResult, "Tool results", "Can modify tool results before the model reads them", GroupTools},
	{hooks.TransformTerminalOutput, "Command output", "Can modify terminal output before the model reads it", GroupTools},
	{hooks.PreLLMCall, "Before reply", "Can reject a message or add context for the agent", GroupReplies},
	{hooks.TransformLLMOutput, "Final answer", "Can rewrite the agent's final answer", GroupReplies},
	{hooks.PostLLMCall, "Reply completed", "Runs after the agent answers your message", GroupReplies},
	{hooks.SessionEnd, "Reply ended", "Runs when a reply ends, including failures and cancellations", GroupReplies},
	{hooks.PreVerify, "Before verification", "Can ask the agent to verify recent code changes", GroupReplies},
	{hooks.InterimMessage, "Progress message", "Receives agent messages between tool calls", GroupReplies},
	{hooks.StreamStart, "Stream started", "Runs when a reply begins to stream", GroupReplies},
	{hooks.StreamDelta, "Stream update", "Receives each chunk of a streaming reply", GroupReplies},
	{hooks.StreamEnd, "Stream ended", "Runs when a reply stops streaming", GroupReplies},
	{hooks.AgentLoopStopped, "Reply stopped", "Receives the reason for an interrupted reply", GroupReplies},
	{hooks.SessionStart, "Session started", "Runs when a session starts", GroupSessions},
	{hooks.SessionOpen, "Session opened", "Runs when a client opens a local session it was not attached to", GroupSessions},
	{hooks.SessionFinalize, "Session closed", "Runs when a session permanently closes", GroupSessions},
	{hooks.SessionReset, "Session reset", "Runs when a client switches to a new session", GroupSessions},
	{hooks.SessionMove, "Session moved", "Runs when a session changes working folder", GroupSessions},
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
	{hooks.SubagentStop, "Subagent finished", "Runs when a subagent finishes a task", GroupHelpers},
	{hooks.SkillLifecycle, "Skill used or changed", "Runs when a skill is loaded, read, changed or installed", GroupHelpers},
	{hooks.PreAPIRequest, "Before model request", "Runs before each request goes to the provider", GroupRequests},
	{hooks.PostAPIRequest, "After model request", "Receives each provider response", GroupRequests},
	{hooks.APIRequestError, "Model request failed", "Runs when a provider request fails", GroupRequests},
	{hooks.PreAuxiliaryCall, "Before helper request", "Runs before each helper model request", GroupRequests},
	{hooks.PostAuxiliaryCall, "After helper request", "Receives each helper model response or error", GroupRequests},
	{hooks.PreTranscription, "Before transcription", "Can set the transcription model, language and prompt", GroupRequests},
	{hooks.AccountExhausted, "Account exhausted", "Runs when a provider account reaches a limit or is rejected", GroupRequests},
	{hooks.CronIncident, "Job incident", "Runs when a scheduled job incident opens, notifies, or closes", GroupRequests},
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
	{hooks.KanbanWorkerStaleClaim, "Worker stalled", "Runs when a worker stalls on a claimed task", GroupBoard},
	{hooks.KanbanDispatchTick, "Task dispatch", "Runs on each task dispatch cycle", GroupBoard},
}

// PointOf returns event metadata for name, or a fallback Point using name as its title.
func PointOf(name string) Point {
	for _, point := range Points {
		if point.Name == name {
			return point
		}
	}
	return Point{Name: name, Title: name}
}

// Place returns the display position of event name in Points. An event Points does not list comes after all of them, so a stable
// sort of an alphabetical list by Place keeps those events alphabetical at the end.
func Place(name string) int {
	for i, point := range Points {
		if point.Name == name {
			return i
		}
	}
	return len(Points)
}

// pointOptions converts Points into config options, each under its group heading.
func pointOptions() []config.Option {
	options := make([]config.Option, len(Points))
	for i, point := range Points {
		options[i] = config.Option{Value: point.Name, Title: point.Title, About: point.About, Group: point.Group}
	}
	return options
}
