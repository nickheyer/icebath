package server

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires describes all agent hook points for the hook listings and doctor.
var Fires = []hooks.Site{
	{Point: hooks.PreLLMCall, By: "the agent", When: "before the agent starts answering a message"},
	{Point: hooks.TransformLLMOutput, By: "the agent", When: "before the final answer is displayed"},
	{Point: hooks.PostLLMCall, By: "the agent", When: "after a turn completes with an answer"},
	{Point: hooks.SessionEnd, By: "the agent", When: "when a turn ends, including failures and cancellations"},
	{Point: hooks.AgentLoopStopped, By: "the agent",
		When: "when a reply is interrupted by you, a new message, a session reset, a pause or shutdown"},
	{Point: hooks.StreamStart, By: "the agent", When: "when streaming starts"},
	{Point: hooks.StreamDelta, By: "the agent", When: "on each streamed chunk"},
	{Point: hooks.StreamEnd, By: "the agent", When: "when streaming ends"},
	{Point: hooks.InterimMessage, By: "the agent", When: "on agent messages between tool calls"},
	{Point: hooks.PreAPIRequest, By: "the agent", When: "before each provider request"},
	{Point: hooks.PostAPIRequest, By: "the agent", When: "when the provider responds"},
	{Point: hooks.APIRequestError, By: "the agent", When: "when a provider request fails"},
	{Point: hooks.TransformAPIErrorClassification, By: "the agent", When: "before a failed request is classified"},
	{Point: hooks.PreAuxiliaryCall, By: "the agent", When: "before each request that keeps a session's prompt cache warm is sent"},
	{Point: hooks.PostAuxiliaryCall, By: "the agent", When: "after each request that keeps a session's prompt cache warm succeeds or fails"},
	{Point: hooks.SessionStart, By: "the agent", When: "when the session prompt is first built"},
	{Point: hooks.SessionOpen, By: "the agent", When: "when a window opens a local session it was not attached to"},
	{Point: hooks.SessionFinalize, By: "the agent", When: "when a session permanently closes"},
	{Point: hooks.SessionReset, By: "the agent", When: "when a window or chat app switches to a new session"},
	{Point: hooks.PostCompaction, By: "the agent", When: "after a session summary is saved"},
	{Point: hooks.CompactionMarked, By: "the agent", When: "after each attempt to compact a session's history, committed or not"},
	{Point: hooks.PreCommand, By: "the agent", When: "before a slash command runs in a session or chat app"},
	{Point: hooks.HumanInputRequest, By: "the agent", When: "when the agent asks you a question"},
	{Point: hooks.HumanInputResolved, By: "the agent", When: "when an input request is answered or cancelled"},
	{Point: hooks.SubagentStart, By: "the agent", When: "before a subagent starts a task"},
	{Point: hooks.SubagentProgress, By: "the agent", When: "each time a subagent starts a tool call"},
	{Point: hooks.SubagentStop, By: "the agent", When: "when a subagent finishes its task"},
}
