package tools

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Toolsets every place that suits the whole agent gets: alpha's core tools, each by the toolset that holds it here
var core = []string{"web", "terminal", "file", "vision", "image_gen", "skills", "browser", "tts", "todo", "memory", "session_search", "clarify",
	"code_execution", "delegation", "cronjob", "kanban", "computer_use", "connections"}

// The core with the toolsets named left out, in order
func coreWithout(left ...string) []string {
	return slices.DeleteFunc(slices.Clone(core), func(name string) bool { return slices.Contains(left, name) })
}

// The coding posture: the core less the board, images and speech, scheduled jobs and the desktop
var coding = coreWithout("kanban", "image_gen", "tts", "cronjob", "computer_use")

// The tools untrusted input may reach, such as the payload of a webhook: searching and reading the web, looking at images, asking
var safeInput = []string{"web", "vision", "clarify"}

// Composite of the core with the toolsets of a place's own, as each chat app's bundle is
func bundle(name, title, about string, extras ...string) tools.Toolset {
	return tools.Toolset{Name: name, Title: title, About: about, Members: append(slices.Clone(core), extras...)}
}

// Chat apps alpha has a bundle of its own for, each with the composite it starts from and what a person calls it
var chats = []struct{ surface, toolset, title string }{
	{"telegram", "icebath-telegram", "Telegram"},
	{"discord", "icebath-discord", "Discord"},
	{"slack", "icebath-slack", "Slack"},
	{"whatsapp", "icebath-whatsapp", "WhatsApp"},
	{"whatsapp_cloud", "icebath-whatsapp", "WhatsApp Business"},
	{"signal", "icebath-signal", "Signal"},
	{"bluebubbles", "icebath-bluebubbles", "BlueBubbles"},
	{"email", "icebath-email", "Email"},
	{"mattermost", "icebath-mattermost", "Mattermost"},
	{"matrix", "icebath-matrix", "Matrix"},
	{"dingtalk", "icebath-dingtalk", "DingTalk"},
	{"feishu", "icebath-feishu", "Feishu"},
	{"wecom", "icebath-wecom", "WeCom"},
	{"wecom_callback", "icebath-wecom-callback", "WeCom callback"},
	{"weixin", "icebath-weixin", "Weixin"},
	{"qqbot", "icebath-qqbot", "QQ"},
	{"yuanbao", "icebath-yuanbao", "Yuanbao"},
	{"sms", "icebath-sms", "SMS"},
}

type registrant struct{}

func Register(registry *tools.Registry) {
	registry.Register(registrant{})
}

func (registrant) Tools() []tools.Def { return nil }

// alpha's table: its feature toolsets as they are here, the composites, and the bundle of each platform as a composite of the same name
func (registrant) Toolsets() []tools.Toolset {
	return []tools.Toolset{
		{Name: "web", About: "Search the web and read pages"},
		{Name: "search", Title: "Web search", About: "Search the web, without reading pages", Members: []string{"web_search"}},
		{Name: "x_search", About: "Search posts and threads on X, once an xAI key or sign-in is set up"},
		{Name: "vision", About: "Look at images"},
		{Name: "video", About: "Watch videos and say what is in them, for a model that takes video", Off: true},
		{Name: "image_gen", About: "Make images"},
		{Name: "video_gen", About: "Make videos from words, an image or a reference", Off: true},
		{Name: "computer_use", About: "Use the apps of this computer in the background, never taking your mouse"},
		{Name: "terminal", About: "Run commands and manage the processes they start"},
		{Name: "skills", About: "Read, make and change skills"},
		{Name: "browser", Title: "Browser", About: "Drive a real browser: pages, clicks, forms, pop-ups, raw commands and saved logins",
			Members: []string{"browser-use", "browser-cdp"}},
		{Name: "cronjob", About: "Make, change, pause and run scheduled jobs"},
		{Name: "file", About: "Read, write, change and search files"},
		{Name: "tts", About: "Turn text into an audio file"},
		{Name: "todo", About: "Plan and track the steps of a task"},
		{Name: "memory", About: "Keep notes and what it knows of you across sessions"},
		{Name: "context_engine", About: "Tools of the context engine in use"},
		{Name: "session_search", About: "Search past sessions and recall what was said"},
		{Name: "connections", About: "Add MCP servers, turn them on and sign in to them"},
		{Name: "projects", About: "Make projects and switch between them"},
		{Name: "clarify", About: "Ask you questions, with choices or open ones"},
		{Name: "code_execution", About: "Run scripts that call tools, saving model calls"},
		{Name: "delegation", About: "Hand tasks to subagents with a context of their own"},
		{Name: "kanban", About: "Work the tasks of the task board, for its workers and for planners"},
		{Name: "discord", About: "Read and take part in a Discord server: messages, members, threads", Off: true},
		{Name: "discord_admin", About: "Manage a Discord server: channels, roles, pins", Off: true},
		{Name: "yuanbao", About: "Group info, members, direct messages and stickers on Yuanbao"},
		{Name: "feishu_doc", About: "Read Feishu documents"},
		{Name: "feishu_drive", About: "Read and answer the comments of Feishu documents"},
		{Name: "spotify", About: "Find and play music on Spotify", Off: true},
		{Name: "a2a", About: "Talk to other agents over A2A", Off: true},
		{Name: "debugging", Title: "Debugging", About: "Find what is wrong: commands, the web and files",
			Members: []string{"terminal", "web", "file"}},
		{Name: "safe", Title: "Safe", About: "Everything but commands: the web, looking at images and making them",
			Members: []string{"web", "vision", "image_gen"}},
		{Name: "coding", Title: "Coding", About: "Files, commands, the web, skills, plans, subagents, images and the browser",
			Members: coding},
		{Name: "icebath-acp", Title: "Code editors", About: "Coding tools for an editor, with no questions asked in chat",
			Members: slices.DeleteFunc(slices.Clone(coding), func(name string) bool { return name == "clarify" })},
		{Name: "icebath-api-server", Title: "API", About: "Every tool a program calling the API can use, with no questions asked",
			Members: coreWithout("kanban", "tts", "clarify", "computer_use")},
		bundle("icebath-cli", "Terminal", "Every tool, with scheduled jobs"),
		bundle("icebath-cron", "Scheduled jobs", "The tools of the terminal, for jobs that run on a schedule"),
		bundle("icebath-telegram", "Telegram", "Every tool, for personal use"),
		bundle("icebath-discord", "Discord", "Every tool, with the Discord tools to turn on", "discord", "discord_admin"),
		bundle("icebath-whatsapp", "WhatsApp", "Every tool, for personal messages"),
		bundle("icebath-slack", "Slack", "Every tool, for a workspace"),
		bundle("icebath-signal", "Signal", "Every tool"),
		bundle("icebath-bluebubbles", "BlueBubbles", "Every tool, for iMessage through a BlueBubbles server"),
		bundle("icebath-email", "Email", "Every tool, for mail"),
		bundle("icebath-mattermost", "Mattermost", "Every tool"),
		bundle("icebath-matrix", "Matrix", "Every tool"),
		bundle("icebath-dingtalk", "DingTalk", "Every tool"),
		bundle("icebath-feishu", "Feishu", "Every tool, with the Feishu document tools", "feishu_doc", "feishu_drive"),
		bundle("icebath-weixin", "Weixin", "Every tool"),
		bundle("icebath-qqbot", "QQ", "Every tool"),
		bundle("icebath-wecom", "WeCom", "Every tool"),
		bundle("icebath-wecom-callback", "WeCom callback", "Every tool"),
		bundle("icebath-yuanbao", "Yuanbao", "Every tool, with the Yuanbao tools", "yuanbao"),
		bundle("icebath-sms", "SMS", "Every tool"),
		{Name: "icebath-webhook", Title: "Webhooks", About: "Only the tools untrusted input may reach", Members: safeInput},
		{Name: "icebath-gateway", Title: "Chat apps", About: "Every chat app's tools together", Members: []string{"icebath-telegram",
			"icebath-discord", "icebath-whatsapp", "icebath-slack", "icebath-signal", "icebath-bluebubbles", "icebath-email", "icebath-sms",
			"icebath-mattermost", "icebath-matrix", "icebath-dingtalk", "icebath-feishu", "icebath-wecom", "icebath-wecom-callback",
			"icebath-weixin", "icebath-qqbot", "icebath-webhook", "icebath-yuanbao"}},
	}
}

// What each place gets: alpha's bundle of each platform it has, and the places alpha had none for decided the same way
func (registrant) Bundles() []tools.Bundle {
	nobody := []string{"clarify"}
	out := []tools.Bundle{
		{Title: "Every other place", About: "Chat apps and places with no toolset of their own", Toolset: "icebath-cli", Open: true},
		{Surface: "tui", Title: "Terminal app", About: "The app you work in, with your projects", Toolset: "icebath-cli", Open: true,
			Adds: []string{"projects"}},
		{Surface: "cli", Title: "Command line", About: "Questions asked from a shell", Toolset: "icebath-cli", Open: true},
		{Surface: "oneshot", Title: "One answer", About: "A single answer printed to a shell", Toolset: "icebath-cli", Open: true},
		{Surface: "cron", Title: "Scheduled jobs", About: "Jobs that run on a schedule", Toolset: "icebath-cron", Open: true},
		{Surface: "acp", Title: "Code editors", About: "Editors that run the agent, such as Zed", Toolset: "icebath-acp", Open: true,
			Leaves: []string{"messaging"}},
		{Surface: "api_server", Title: "API", About: "Programs that call the HTTP API", Toolset: "icebath-api-server", Open: true,
			Leaves: []string{"messaging"}},
		{Surface: "webhook", Title: "Webhooks", About: "Events that other services post", Toolset: "icebath-webhook"},
		{Surface: "mcp-events", Title: "MCP events", About: "Events MCP servers send", Toolset: "icebath-webhook"},
		{Surface: "kanban", Title: "Task board", About: "Workers the task board starts", Toolset: "icebath-cli", Open: true},
		{Surface: "room", Title: "Rooms", About: "Replies of the members of a room, where nobody answers a question", Toolset: "icebath-cli",
			Open: true, Leaves: nobody},
		{Surface: "bots", Title: "Bots", About: "Messages from bots, where nobody answers a question", Toolset: "icebath-cli", Open: true,
			Leaves: nobody},
		{Surface: "meet", Title: "Google Meet", About: "The bot that takes part in calls", Toolset: "icebath-cli", Open: true,
			Leaves: nobody},
		{Surface: "batch", Title: "Batches", About: "Runs over a dataset of prompts", Toolset: "icebath-cli", Open: true},
		{Surface: "loop", Title: "Loops", About: "Prompts that run again and again", Toolset: "icebath-cron", Open: true},
		{Surface: "heartbeat", Title: "Heartbeats", About: "Check-ins that come back to a chat", Toolset: "icebath-cron", Open: true},
		{Surface: "background", Title: "Background tasks", About: "Tasks a session hands to the background", Toolset: "icebath-cli",
			Open: true},
		{Surface: "curator", Title: "Skill curator", About: "Runs that tidy the skills", Toolset: "icebath-cron", Open: true},
		{Surface: "memory_review", Title: "Memory review", About: "Runs that review what was learned", Toolset: "icebath-cron", Open: true},
		{Surface: "teams-pipeline", Title: "Teams meetings", About: "Summaries of Teams meetings", Toolset: "icebath-cron", Open: true},
	}
	for _, chat := range chats {
		out = append(out, tools.Bundle{Surface: chat.surface, Title: chat.title, About: "Chats in " + chat.title, Toolset: chat.toolset,
			Open: true})
	}
	return out
}
