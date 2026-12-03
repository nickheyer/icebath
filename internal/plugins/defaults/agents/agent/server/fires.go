package server

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the agent the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreLLMCall, By: "the agent", When: "as a message is about to start a reply"},
	{Point: hooks.TransformLLMOutput, By: "the agent", When: "as the reply a turn ends with is about to be shown"},
	{Point: hooks.PostLLMCall, By: "the agent", When: "once a turn ended with a reply and was not stopped"},
	{Point: hooks.SessionEnd, By: "the agent", When: "as each turn ends, however it ended"},
	{Point: hooks.AgentLoopStopped, By: "the agent",
		When: "as a reply is stopped from outside before it ended: by you, a new message, a new session, a pause or icebath stopping"},
	{Point: hooks.StreamStart, By: "the agent", When: "as a reply begins to stream"},
	{Point: hooks.StreamDelta, By: "the agent", When: "on each piece of a reply as it streams"},
	{Point: hooks.StreamEnd, By: "the agent", When: "as a reply stops streaming"},
	{Point: hooks.InterimMessage, By: "the agent", When: "on what the agent says between its steps"},
	{Point: hooks.PreAPIRequest, By: "the agent", When: "before each request of a turn goes to the provider"},
	{Point: hooks.PostAPIRequest, By: "the agent", When: "as the provider answers a request of a turn"},
	{Point: hooks.APIRequestError, By: "the agent", When: "as a request of a turn to the provider fails"},
	{Point: hooks.TransformAPIErrorClassification, By: "the agent", When: "as a failed request is about to be classified"},
	{Point: hooks.SessionStart, By: "the agent", When: "as the prompt of a session is built for the first time"},
	{Point: hooks.SessionFinalize, By: "the agent", When: "as a session closes for good"},
	{Point: hooks.SessionReset, By: "the agent", When: "as a window or a chat app leaves its session for a new one"},
	{Point: hooks.PostCompaction, By: "the agent", When: "once a summary of a long session is stored"},
	{Point: hooks.PreCommand, By: "the agent", When: "before a slash command typed in a session or a chat app runs"},
	{Point: hooks.HumanInputRequest, By: "the agent", When: "as the agent asks you a question"},
	{Point: hooks.HumanInputResolved, By: "the agent", When: "once a question of the agent was answered or given up"},
	{Point: hooks.SubagentStart, By: "the agent", When: "as a subagent is about to start a task"},
	{Point: hooks.SubagentProgress, By: "the agent", When: "each time a subagent starts a tool call"},
	{Point: hooks.SubagentStop, By: "the agent", When: "as a subagent finishes its task"},
}
