package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Codex app",
		About: "Run agent sessions through Codex",
		Into:  transportconfig.Key,
		Order: 70,
		Domain: &config.Domain{
			Domain:  "codex",
			Service: codexappserverv1connect.CodexAppServiceName,
			RPCs:    []string{"Status", "Use", "Install", "Account", "SignIn", "SignOut", "Extras"},
			Label:   "Codex app",
		},
		Settings: []config.Setting{
			{Key: SignIn, Title: "Sign-in", About: "Account source for Codex authentication.", Default: ByIcebath, Apply: config.NextMessage,
				Help: "icebath manages provider credentials and gives Codex a short-lived token.",
				Options: config.Options(
					config.Option{Value: ByIcebath, Title: "Provider account", About: "Use the provider account managed by icebath"},
					config.Option{Value: ByCodex, Title: "Codex account", About: "Use the account signed in through Codex"},
				)},
			{Key: Sandbox, Title: "Sandbox", About: "File access for Codex commands.", Default: Workspace,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: ReadOnly, Title: "Read only", About: "Allow reading files without edits"},
					config.Option{Value: Workspace, Title: "Workspace", About: "Allow edits only in the session working folder"},
					config.Option{Value: FullAccess, Title: "Full access", About: "Run commands without sandbox restrictions"},
				)},
			{Key: Network, Title: "Network", About: "Allow network access from the workspace sandbox.", Default: false,
				Apply: config.NextMessage},
			{Key: Asks, Title: "Approvals", About: "When Codex requests approval through icebath.", Default: OnRequest,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: OnRequest, Title: "On request", About: "Ask before actions outside the sandbox"},
					config.Option{Value: Untrusted, Title: "Untrusted commands", About: "Ask before commands not known to be safe"},
					config.Option{Value: Never, Title: "Never", About: "Fail blocked actions without asking"},
				)},
			{Key: Tools, Title: "Available tools", About: "Session tools to expose alongside Codex's built-in tools.", Default: Beside,
				Help:  "Codex has built-in shell and file tools. Select All to also expose their icebath equivalents.",
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: Beside, Title: "Extras only", About: "Expose tools except shell and files"},
					config.Option{Value: All, Title: "All", About: "Expose all session tools, including shell and files"},
					config.Option{Value: None, Title: "None", About: "Use only Codex built-in tools"},
				)},
			{Key: Servers, Title: "MCP servers", About: "Program that runs profile MCP servers for Codex.", Default: ServersCodex,
				Help:  "Codex runs compatible servers directly. Servers requiring icebath authentication or unsupported settings stay managed by icebath.",
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: ServersCodex, Title: "Codex", About: "Codex runs compatible servers and icebath runs the rest"},
					config.Option{Value: ServersIcebath, Title: "icebath", About: "icebath runs all MCP servers and exposes their tools"},
					config.Option{Value: ServersOff, Title: "Off", About: "Do not pass profile MCP servers to Codex"},
				)},
			{Key: Compaction, Title: "Compaction", About: "When Codex compacts long sessions.", Default: ByItself,
				Help: "Use /compress to compact immediately, regardless of this setting.", Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: ByItself, Title: "Auto", About: "Compact when the context window is nearly full"},
					config.Option{Value: Early, Title: "Early", About: "Use the configured session compaction threshold"},
					config.Option{Value: Off, Title: "Manual", About: "Compact only with /compress"},
				)},
			{Key: Summary, Title: "Reasoning summary", About: "How much reasoning detail Codex returns with each reply.", Default: SummaryAuto,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: SummaryAuto, Title: "Auto"},
					config.Option{Value: SummaryConcise, Title: "Short"},
					config.Option{Value: SummaryDetailed, Title: "Detailed"},
					config.Option{Value: SummaryNone, Title: "None"},
				)},
			{Key: Search, Title: "Web search", About: "Web search mode for Codex.", Default: SearchCached, Apply: config.NextMessage,
				Help: "Cached mode uses older page snapshots from OpenAI to reduce exposure to live web content.", Options: config.Options(
					config.Option{Value: SearchOff, Title: "Off"},
					config.Option{Value: SearchCached, Title: "Cached", About: "Use cached page snapshots"},
					config.Option{Value: SearchLive, Title: "Live", About: "Fetch current pages"},
				)},
			{Key: Program, Title: "Program", About: "Path to the codex executable.",
				Help: "Leave blank to find it on PATH.", Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathProgram}, Apply: config.NextMessage, Advanced: true},
			{Key: Install, Title: "Install", About: "Install Codex with the package manager when it is missing.", Default: true, Advanced: true},
			{Key: Folder, Title: "Folder", About: "Folder for Codex threads and settings.",
				Help: "Leave blank to use CODEX_HOME or ~/.codex.", Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFolder}, Apply: config.NextMessage, Advanced: true},
			{Key: Silence, Title: "Response timeout", About: "Maximum time without Codex output before stopping the request.", Default: 10 * time.Minute,
				Empty: true, Unlimited: true, Min: config.Bound(time.Second), Advanced: true},
			{Key: Idle, Title: "Idle timeout", About: "Stop the Codex app server after this much inactivity.", Default: 15 * time.Minute,
				Empty: true, Unlimited: true, Min: config.Bound(time.Second), Advanced: true},
		},
	}})
}
