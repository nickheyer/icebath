package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of skills, skills the skills of the profile whose settings are read to tick from and apps the apps a skill can be
// turned off in alone
func Register(cfg *config.Config, skills func(values *config.Config) []config.Option, apps func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Skills",
		About: "Instructions loaded for specific tasks",
		Group: config.GroupAbilities,
		Order: 60,
		Settings: []config.Setting{
			{Key: Disabled, Title: "Disabled", About: "Skills unavailable to the agent.", Default: []string{}, OptionsOf: skills,
				Slash: "skills", Custom: true},
			{Key: ProjectDiscovery, Title: "Projects", About: "Load skills from the session's trusted project.",
				Help: "Project skills are read from the project's .icebath/skills and .agents/skills folders.", Default: true},
			{Key: WriteApproval, Title: "Approval", About: "Ask before the agent creates, changes or deletes a skill.",
				Help: "Unattended writes wait for approval in /skills pending.", Default: false},
			{Key: PendingExpiry, Title: "Approval expiry", About: "Time to approve a skill change before it expires.",
				Help: "Applies when a skill change needs approval during unattended work.", Default: 30 * 24 * time.Hour,
				Unit: 24 * time.Hour, Empty: true, Advanced: true},
			{Key: CreationNudge, Title: "Interval", About: "Tool calls between reviews for potential new skills.",
				Default: 10, Counts: "tool calls", Empty: true, Least: config.Num(1), Advanced: true, Apply: config.NewSessions},
			{Key: IndexDescLimit, Title: "Index width", About: "Characters of each skill description shown in the skills index.",
				Help: "A wider index finds skills better and costs more tokens in every session.", Default: 60, Counts: "characters",
				Least: config.Num(60), Most: config.Num(1024), Clamp: true, Advanced: true, Apply: config.NewSessions},
			{Key: Tier1Advisory, Title: "Precheck", About: "Show a quick safety scan of a skill when you install it.",
				Help: "Uses skillevaluator when installed. Results are advisory and do not block installation.", Default: true},
			{Key: AutoLoad, Title: "Preloaded", About: "Skills loaded at session startup.", Default: []string{}, OptionsOf: skills,
				Apply: config.NewSessions},
			{Key: ExternalDirs, Title: "Folders", About: "Shared skill folders searched after the profile's own folder.",
				Help:    "For duplicate names, profile skills take priority, then the first matching folder in this list.",
				Default: []string{}, Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines, Entry: &config.Entry{Noun: "folder"},
				Ordered: true},
			{Key: TrustedProjectDirs, Title: "Trusted projects", About: "Project folders allowed to provide skills.", Default: []string{}, Slash: "skills",
				Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines, Entry: &config.Entry{Noun: "folder"}, Custom: true},
			{Key: PlatformDisabled, Title: "Apps", About: "Skills disabled in specific apps.",
				Default: map[string]any{}, Slash: "skills", Custom: true, Entry: &config.Entry{Noun: "app", Names: apps, Fields: []config.Setting{
					{Title: "Disabled", About: "Skills disabled in this app.", Default: []string{}, OptionsOf: skills},
				}}},
			{Key: GuardAgentCreated, Title: "Guard", About: "Scan each skill the agent writes and undo a write that the scan blocks.",
				Default: false, Advanced: true},
			{Key: Ledger, Title: "History", About: "Record each change to a skill with the files before and after, so you can undo the change.",
				Default: true, Advanced: true},
			{Key: TemplateVars, Title: "Variables", About: "Expand skill folder, session ID and Python interpreter variables.",
				Help: "The skill writes them as ${ICEBATH_SKILL_DIR}, ${ICEBATH_SESSION_ID} and ${ICEBATH_PYTHON}.", Default: true, Advanced: true},
			{Key: InlineShell, Title: "Snippets", About: "Run shell snippets when loading a skill and insert their output.",
				Help: "Snippets are written as !`command`. Never for skills from the community hub.", Default: false, Advanced: true},
			{Key: InlineShellTimeout, Title: "Timeout", About: "Time limit for one shell snippet in a skill.", Default: 10 * time.Second,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: LedgerMaxBytes, Title: "Limit", About: "Maximum history size before deleting the oldest entries.",
				Default: 5 * 1024 * 1024, Empty: true, Counts: config.Bytes, Least: config.Num(1), Advanced: true},
			{Key: CreateDir, Title: "Destination", About: "The folder for new skills.", Default: "skills",
				Advanced: true, Path: &config.Path{Kind: config.PathFolder, InProfile: true}},
			{Key: BundlesDir, Title: "Bundles", About: "The folder for skill bundles.", Default: "skill-bundles",
				Env: []string{"ICEBATH_BUNDLES_DIR"}, Advanced: true, Path: &config.Path{Kind: config.PathFolder, InProfile: true}},
		},
	}})
}
