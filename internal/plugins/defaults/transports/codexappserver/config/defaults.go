package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Codex app",
		About: "Codex doing the agent's work for providers set to it",
		Group: config.GroupModels,
		Order: 70,
		Settings: []config.Setting{
			{Key: SignIn, Title: "Sign-in", About: "Whose sign-in Codex uses to reach the model.", Default: ByIcebath, Apply: config.NextMessage,
				Help: "The provider's account stays in icebath, which renews it and hands Codex only a short-lived token.",
				Options: config.Options(
					config.Option{Value: ByIcebath, Title: "The provider's account", About: "The account icebath keeps for the provider"},
					config.Option{Value: ByCodex, Title: "Codex's own", About: "What you signed in to Codex itself with"},
				)},
			{Key: Sandbox, Title: "Sandbox", About: "What the commands Codex runs may read and change.", Default: Workspace,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: ReadOnly, Title: "Read only", About: "Commands read files and change nothing"},
					config.Option{Value: Workspace, Title: "Workspace", About: "Commands change files of the session's folder alone"},
					config.Option{Value: FullAccess, Title: "Full access", About: "Commands do anything you can, with no sandbox"},
				)},
			{Key: Network, Title: "Network", About: "Let commands in the workspace sandbox reach the network.", Default: false,
				Apply: config.NextMessage},
			{Key: Asks, Title: "Asks", About: "When Codex asks before it acts, each ask going through your approvals.", Default: OnRequest,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: OnRequest, Title: "When it needs to", About: "Before it acts beyond the sandbox"},
					config.Option{Value: Untrusted, Title: "Unless known safe", About: "Before every command not known to be safe"},
					config.Option{Value: Never, Title: "Never", About: "What the sandbox stops fails without asking"},
				)},
			{Key: Tools, Title: "Tools offered", About: "Which of the session's tools Codex may call beside the ones it has.", Default: Beside,
				Help:  "Codex runs commands and changes files by itself, so those of icebath are left out unless you offer every tool.",
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: Beside, Title: "All but shell and files", About: "Codex runs commands and changes files itself"},
					config.Option{Value: All, Title: "All", About: "Every tool of the session, commands and files too"},
					config.Option{Value: None, Title: "None", About: "Codex works with the tools it has alone"},
				)},
			{Key: Compaction, Title: "Compaction", About: "When Codex shortens a long session to fit the model.", Default: ByItself,
				Help: "Whatever this says, /compress asks Codex to shorten it at once.", Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: ByItself, Title: "When Codex sees fit", About: "As the model's window nears full"},
					config.Option{Value: Early, Title: "At the summary trigger", About: "Once the window is as full as Start at of long sessions says"},
					config.Option{Value: Off, Title: "Only with /compress", About: "Never by itself"},
				)},
			{Key: Summary, Title: "Thinking shown", About: "How much of the reasoning of Codex streams to you.", Default: SummaryAuto,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: SummaryAuto, Title: "As the model decides"},
					config.Option{Value: SummaryConcise, Title: "Short"},
					config.Option{Value: SummaryDetailed, Title: "Detailed"},
					config.Option{Value: SummaryNone, Title: "None"},
				)},
			{Key: Search, Title: "Web search", About: "Whether Codex searches the web by itself.", Default: SearchCached, Apply: config.NextMessage,
				Help: "Cached results are those OpenAI keeps of the web, which are older but safer to read.", Options: config.Options(
					config.Option{Value: SearchOff, Title: "Off", About: "Codex does not search the web"},
					config.Option{Value: SearchCached, Title: "Cached", About: "Pages as OpenAI last kept them"},
					config.Option{Value: SearchLive, Title: "Live", About: "Pages as they are now"},
				)},
			{Key: Program, Title: "Program", About: "The codex program the app server is started from.", Default: "", Zero: "Found for you",
				Help: "A name on your PATH or a full path. Left as it is, the codex the package manager finds or installs.",
				Path: &config.Path{Kind: config.PathProgram}, Apply: config.NextMessage, Advanced: true},
			{Key: Install, Title: "Install", About: "Install Codex with the package manager when it is missing.", Default: true, Advanced: true},
			{Key: Folder, Title: "Folder", About: "The folder where Codex keeps threads and settings.", Default: "", Zero: "Codex's own",
				Help: "Codex's own is the folder CODEX_HOME names, else .codex in your home folder.", Path: &config.Path{Kind: config.PathFolder},
				Apply: config.NextMessage, Advanced: true},
			{Key: Silence, Title: "Silence", About: "Longest Codex may say nothing before the work is given up.", Default: 10 * time.Minute,
				Zero: "No limit", Min: config.Bound(0), Advanced: true},
			{Key: Idle, Title: "Idle stop", About: "How long a Codex app server serves nothing before it ends.", Default: 15 * time.Minute,
				Zero: "Never", Min: config.Bound(0), Advanced: true},
		},
	}})
}
