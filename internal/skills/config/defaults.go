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
		About: "Instructions the agent loads for certain kinds of work",
		Group: config.GroupAbilities,
		Order: 60,
		Settings: []config.Setting{
			{Key: Disabled, Title: "Disabled", About: "Skills that the agent is never offered.", Default: []string{}, OptionsOf: skills,
				Slash: "skills", Custom: true},
			{Key: ProjectDiscovery, Title: "Projects", About: "Load the skills of a trusted project that the session works in.",
				Help: "Project skills are read from the .icebath/skills and .agents/skills folders of the project.", Default: true},
			{Key: WriteApproval, Title: "Approval", About: "Ask before the agent creates, changes or deletes a skill.",
				Help: "Where nobody can answer, such as in a scheduled job, the write waits for you. Review it with /skills pending.", Default: false},
			{Key: PendingExpiry, Title: "Waiting writes", About: "How long a write held for your approval waits before it is dropped.",
				Help: "A write is held when it needs your approval and nobody could give it where it was made.", Default: 30 * 24 * time.Hour,
				Unit: 24 * time.Hour, Zero: "Forever", Advanced: true},
			{Key: CreationNudge, Title: "Interval", About: "Tool calls between reviews of the conversation for a skill to write.",
				Default: 10, Counts: "tool calls", Zero: "Never", Least: config.Num(0), Advanced: true, Apply: config.NewSessions},
			{Key: Tier1Advisory, Title: "Precheck", About: "Show a quick safety scan of a skill when you install it.",
				Help: "The scan uses the skillevaluator command when it is installed. The scan never blocks an install.", Default: true},
			{Key: AutoLoad, Title: "Preloaded", About: "Skills loaded into every session from its start.", Default: []string{}, OptionsOf: skills,
				Apply: config.NewSessions},
			{Key: ExternalDirs, Title: "Folders", About: "Folders of skills shared with other tools, read after the profile's own.",
				Help:    "A skill in the profile's own folder wins over one of the same name here, and one in a higher folder over a lower one.",
				Default: []string{}, Path: &config.Path{Kind: config.PathFolder}, Entry: &config.Entry{Noun: "folder"}, Ordered: true},
			{Key: TrustedProjectDirs, Title: "Trusted projects", About: "Project folders whose own skills load.", Default: []string{}, Slash: "skills",
				Path: &config.Path{Kind: config.PathFolder}, Entry: &config.Entry{Noun: "folder"}, Custom: true},
			{Key: PlatformDisabled, Title: "Apps", About: "Skills turned off in one app only, such as this app.",
				Default: map[string]any{}, Slash: "skills", Custom: true, Entry: &config.Entry{Noun: "app", Names: apps, Fields: []config.Setting{
					{Title: "Disabled", About: "The skills turned off in this app.", Default: []string{}, OptionsOf: skills},
				}}},
			{Key: GuardAgentCreated, Title: "Guard", About: "Scan each skill the agent writes and undo a write that the scan blocks.",
				Default: false, Advanced: true},
			{Key: Ledger, Title: "History", About: "Record each change to a skill with the files before and after, so you can undo the change.",
				Default: true, Advanced: true},
			{Key: TemplateVars, Title: "Variables", About: "Fill in the folder of a skill, the session ID and the Python its scripts run on where the skill names them.",
				Help: "The skill names them as ${ICEBATH_SKILL_DIR}, ${ICEBATH_SESSION_ID} and ${ICEBATH_PYTHON}.", Default: true, Advanced: true},
			{Key: InlineShell, Title: "Snippets", About: "Run the shell snippets of a skill as the skill loads, and put in their output.",
				Help: "Snippets are written as !`command`. Never for skills from the community hub.", Default: false, Advanced: true},
			{Key: InlineShellTimeout, Title: "Timeout", About: "How long one shell snippet of a skill may run.", Default: 10 * time.Second,
				Zero: "10 seconds", Advanced: true},
			{Key: LedgerMaxBytes, Title: "Limit", About: "How large the change history may grow before its oldest entries go.",
				Default: 5 * 1024 * 1024, Zero: "No limit", Counts: config.Bytes, Least: config.Num(0), Advanced: true},
			{Key: CreateDir, Title: "Destination", About: "The folder that new skills are written to.", Default: "", Zero: "Profile's skills folder",
				Advanced: true, Path: &config.Path{Kind: config.PathFolder}},
			{Key: BundlesDir, Title: "Bundles", About: "The folder of skill bundles.", Default: "", Zero: "Profile's bundles folder",
				Env: []string{"ICEBATH_BUNDLES_DIR"}, Advanced: true, Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}
