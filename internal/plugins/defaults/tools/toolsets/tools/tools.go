package tools

import (
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// core lists the baseline toolsets enabled on full-featured surfaces.
var core = []string{"web", "terminal", "file", "vision", "image_gen", "skills", "browser", "tts", "todo", "memory", "session_search", "clarify",
	"code_execution", "delegation", "cronjob", "webhooks", "kanban", "computer_use", "connections"}

// coreWithout returns core excluding the named toolsets.
func coreWithout(left ...string) []string {
	return slices.DeleteFunc(slices.Clone(core), func(name string) bool { return slices.Contains(left, name) })
}

// coding is the core toolset minus board, media generation, cron, webhook, and desktop tools, built on first use.
var coding = sync.OnceValue(func() []string {
	return coreWithout("kanban", "image_gen", "tts", "cronjob", "webhooks", "computer_use")
})

// safeInput lists the restricted toolsets permitted for untrusted webhook and event payloads.
var safeInput = []string{"web", "vision", "clarify"}

// bundle creates a composite toolset combining core with surface-specific extras.
func bundle(name, title, about string, extras ...string) tools.Toolset {
	return tools.Toolset{Name: name, Title: title, About: about, Members: append(slices.Clone(core), extras...)}
}

// chats maps supported chat platforms to their composite toolset and display title.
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

// Toolsets returns built-in feature toolsets, composites, and platform bundles.
func (registrant) Toolsets() []tools.Toolset {
	return []tools.Toolset{
		{Name: "web", About: "Search the web and read pages"},
		{Name: "search", Title: "Web search", About: "Search the web without reading pages", Members: []string{"web_search"}},
		{Name: "x_search", About: "Search posts and threads on X (requires xAI key or sign-in)"},
		{Name: "vision", About: "Analyze images"},
		{Name: "video", About: "Analyze video content with multimodal models", Off: true},
		{Name: "image_gen", About: "Generate images"},
		{Name: "video_gen", About: "Generate videos from text prompts, images, or references", Off: true},
		{Name: "computer_use", About: "Control desktop apps in the background without taking the mouse"},
		{Name: "terminal", About: "Run commands and manage background processes"},
		{Name: "skills", About: "Read, create, and update skills"},
		{Name: "browser", Title: "Browser", About: "Automate a browser: pages, clicks, forms, pop-ups, raw commands, and saved accounts",
			Members: []string{"browser-use", "browser-cdp"}},
		{Name: "cronjob", About: "Create, update, pause, and run scheduled jobs"},
		{Name: "webhooks", About: "Create, list, test, and remove webhooks that start runs from external events"},
		{Name: "file", About: "Read, write, patch, and search files"},
		{Name: "tts", About: "Convert text into audio files"},
		{Name: "todo", About: "Plan and track task steps"},
		{Name: "memory", About: "Save notes and user context across sessions"},
		{Name: "context_engine", About: "Tools from the active context engine"},
		{Name: "session_search", About: "Search past sessions and recall prior conversations"},
		{Name: "connections", About: "Add, enable, and sign in to MCP servers"},
		{Name: "projects", About: "Create and switch between projects"},
		{Name: "clarify", About: "Ask clarifying multiple-choice or free-text questions"},
		{Name: "code_execution", About: "Run scripts that call tools to reduce model round-trips"},
		{Name: "delegation", About: "Delegate tasks to subagents with isolated context"},
		{Name: "kanban", About: "Manage and execute task board items"},
		{Name: "discord", About: "Read and post in Discord servers: messages, members, and threads", Off: true},
		{Name: "discord_admin", About: "Manage Discord servers: channels, roles, and pins", Off: true},
		{Name: "yuanbao", About: "Group info, members, direct messages, and stickers on Yuanbao"},
		{Name: "matrix", About: "Create Matrix rooms, invite people, and set presence"},
		{Name: "feishu_doc", About: "Read Feishu documents"},
		{Name: "feishu_drive", About: "Read and reply to Feishu document comments"},
		{Name: "spotify", About: "Search and play music on Spotify", Off: true},
		{Name: "a2a", About: "Communicate with other agents over A2A", Off: true},
		{Name: "debugging", Title: "Debugging", About: "Diagnostics: commands, web search, and files",
			Members: []string{"terminal", "web", "file"}},
		{Name: "safe", Title: "Safe", About: "Read-only web, vision, and image generation without shell commands",
			Members: []string{"web", "vision", "image_gen"}},
		{Name: "coding", Title: "Coding", About: "Files, commands, web, skills, plans, subagents, images, and browser",
			Members: coding()},
		{Name: "icebath-acp", Title: "Code editors", About: "Coding tools for editors without interactive prompts",
			Members: slices.DeleteFunc(slices.Clone(coding()), func(name string) bool { return name == "clarify" })},
		{Name: "icebath-api-server", Title: "API", About: "Non-interactive tools for HTTP API callers",
			Members: coreWithout("kanban", "tts", "clarify", "computer_use")},
		bundle("icebath-cli", "Clients", "All core tools plus scheduled jobs"),
		bundle("icebath-cron", "Scheduled jobs", "Core tools for scheduled jobs"),
		bundle("icebath-telegram", "Telegram", "All core tools for personal messaging"),
		bundle("icebath-discord", "Discord", "All core tools plus Discord server tools", "discord", "discord_admin"),
		bundle("icebath-whatsapp", "WhatsApp", "All core tools for personal messaging"),
		bundle("icebath-slack", "Slack", "All core tools for workspaces"),
		bundle("icebath-signal", "Signal", "All core tools"),
		bundle("icebath-bluebubbles", "BlueBubbles", "All core tools for iMessage via BlueBubbles"),
		bundle("icebath-email", "Email", "All core tools for email"),
		bundle("icebath-mattermost", "Mattermost", "All core tools"),
		bundle("icebath-matrix", "Matrix", "All core tools plus Matrix room tools", "matrix"),
		bundle("icebath-dingtalk", "DingTalk", "All core tools"),
		bundle("icebath-feishu", "Feishu", "All core tools plus Feishu document tools", "feishu_doc", "feishu_drive"),
		bundle("icebath-weixin", "Weixin", "All core tools"),
		bundle("icebath-qqbot", "QQ", "All core tools"),
		bundle("icebath-wecom", "WeCom", "All core tools"),
		bundle("icebath-wecom-callback", "WeCom callback", "All core tools"),
		bundle("icebath-yuanbao", "Yuanbao", "All core tools plus Yuanbao tools", "yuanbao"),
		bundle("icebath-sms", "SMS", "All core tools"),
		{Name: "icebath-webhook", Title: "Webhooks", About: "Restricted toolset for untrusted input", Members: safeInput},
		{Name: "icebath-gateway", Title: "Chat apps", About: "Combined tools across all chat platforms", Members: []string{"icebath-telegram",
			"icebath-discord", "icebath-whatsapp", "icebath-slack", "icebath-signal", "icebath-bluebubbles", "icebath-email", "icebath-sms",
			"icebath-mattermost", "icebath-matrix", "icebath-dingtalk", "icebath-feishu", "icebath-wecom", "icebath-wecom-callback",
			"icebath-weixin", "icebath-qqbot", "icebath-webhook", "icebath-yuanbao"}},
	}
}

// Bundles returns default toolset assignments per surface.
func (registrant) Bundles() []tools.Bundle {
	nobody := []string{"clarify"}
	out := []tools.Bundle{
		{Title: "Every other place", About: "Surfaces and chat platforms without a dedicated toolset", Toolset: "icebath-cli", Open: true},
		{Surface: "tui", Title: "Terminal programs", About: "Clients that run in a terminal, with project management", Toolset: "icebath-cli",
			Open: true, Adds: []string{"projects"}},
		{Surface: "cli", Title: "Shell sessions", About: "Interactive sessions started from a shell", Toolset: "icebath-cli", Open: true},
		{Surface: "oneshot", Title: "One answer", About: "Single answers a client asks for", Toolset: "icebath-cli", Open: true},
		{Surface: "local", Title: "Other clients", About: "Clients that name no kind, with project management", Toolset: "icebath-cli",
			Open: true, Adds: []string{"projects"}},
		{Surface: "cron", Title: "Scheduled jobs", About: "Jobs running on a schedule", Toolset: "icebath-cron", Open: true},
		{Surface: "acp", Title: "Code editors", About: "Editors running the agent (such as Zed)", Toolset: "icebath-acp", Open: true,
			Leaves: []string{"messaging"}},
		{Surface: "api_server", Title: "API", About: "Programs calling the HTTP API", Toolset: "icebath-api-server", Open: true,
			Leaves: []string{"messaging"}},
		{Surface: "webhook", Title: "Webhooks", About: "Events posted by external services", Toolset: "icebath-webhook"},
		{Surface: "mcp-events", Title: "MCP events", About: "Events emitted by MCP servers", Toolset: "icebath-webhook"},
		{Surface: "kanban", Title: "Task board", About: "Workers launched by the task board", Toolset: "icebath-cli", Open: true},
		{Surface: "room", Title: "Rooms", About: "Room replies without interactive prompts", Toolset: "icebath-cli",
			Open: true, Leaves: nobody},
		{Surface: "bots", Title: "Bots", About: "Bot messages without interactive prompts", Toolset: "icebath-cli", Open: true,
			Leaves: nobody},
		{Surface: "meet", Title: "Google Meet", About: "Google Meet call assistant", Toolset: "icebath-cli", Open: true,
			Leaves: nobody},
		{Surface: "batch", Title: "Batches", About: "Batch runs over a dataset of prompts", Toolset: "icebath-cli", Open: true},
		{Surface: "loop", Title: "Loops", About: "Repeated prompt loops", Toolset: "icebath-cron", Open: true},
		{Surface: "heartbeat", Title: "Heartbeats", About: "Periodic check-ins for a session", Toolset: "icebath-cron", Open: true},
		{Surface: "background", Title: "Background tasks", About: "Background tasks spawned by a session", Toolset: "icebath-cli",
			Open: true},
		{Surface: "curator", Title: "Skill curator", About: "Runs that curate and organize skills", Toolset: "icebath-cron", Open: true},
		{Surface: "memory_review", Title: "Memory review", About: "Runs that review saved memories", Toolset: "icebath-cron", Open: true},
		{Surface: "teams-pipeline", Title: "Teams meetings", About: "Summaries of Teams meetings", Toolset: "icebath-cron", Open: true},
	}
	for _, chat := range chats {
		out = append(out, tools.Bundle{Surface: chat.surface, Title: chat.title, Toolset: chat.toolset, Open: true})
	}
	return out
}
