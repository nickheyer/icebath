package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Facts the status line of a chat says, by the names Status facts takes (alpha's display.status_bar.fields, with the tree's own): the
// profile, the project, the model, the effort, the speed, approvals skipped, the context as a share and in tokens or either alone, the
// cost, the time of the session, the summaries, the share read from the cache, the latency and the writing speed of the model, the
// mixture, the background tasks, the subagents, the messages put aside, the voice and the battery
const (
	FieldProfile       = "profile"
	FieldProject       = "cwd"
	FieldModel         = "model"
	FieldEffort        = "effort"
	FieldSpeed         = "speed"
	FieldApprovals     = "approvals"
	FieldContext       = "context"
	FieldContextShare  = "context_pct"
	FieldContextTokens = "context_detail"
	FieldCost          = "cost"
	FieldDuration      = "duration"
	FieldCompressions  = "compressions"
	FieldCacheHit      = "cache_hit"
	FieldLatency       = "latency"
	FieldRate          = "tps"
	FieldMixture       = "mixture"
	FieldBackground    = "bg_tasks"
	FieldSubagents     = "bg_subagents"
	FieldStash         = "stash"
	FieldVoice         = "voice"
	FieldBattery       = "battery"
)

// Facts of the status line in the order it says them
func Fields() []config.Option {
	return []config.Option{
		{Value: FieldProfile, Title: "Profile", About: "The profile the session runs on"},
		{Value: FieldProject, Title: "Project", About: "The project the session works in"},
		{Value: FieldModel, Title: "Model", About: "The model and the provider that runs it"},
		{Value: FieldEffort, Title: "Effort", About: "How hard the model thinks"},
		{Value: FieldSpeed, Title: "Speed", About: "Whether the model is asked to answer faster"},
		{Value: FieldApprovals, Title: "Approvals", About: "That commands run without asking"},
		{Value: FieldContext, Title: "Context", About: "How full the context of the model is, as a share and in tokens"},
		{Value: FieldContextShare, Title: "Context share", About: "How full the context of the model is, as a share alone"},
		{Value: FieldContextTokens, Title: "Context tokens", About: "The tokens in the context and how many fit, without the share"},
		{Value: FieldCost, Title: "Cost", About: "What the session cost so far"},
		{Value: FieldDuration, Title: "Session time", About: "How long ago the session began"},
		{Value: FieldCompressions, Title: "Summaries", About: "How often older messages were summarized"},
		{Value: FieldCacheHit, Title: "Cache reads", About: "The share of the prompt the provider read from a cache"},
		{Value: FieldLatency, Title: "Latency", About: "How long the model took to answer, on average over the last calls"},
		{Value: FieldRate, Title: "Writing speed", About: "The tokens a second the model wrote over the last calls"},
		{Value: FieldMixture, Title: "Mixture", About: "The mixture replies go through"},
		{Value: FieldBackground, Title: "Background tasks", About: "The background tasks the session started that still run"},
		{Value: FieldSubagents, Title: "Subagents", About: "The subagents a reply runs"},
		{Value: FieldStash, Title: "Put aside", About: "The messages put aside in the prompt"},
		{Value: FieldVoice, Title: "Voice", About: "What you say while you record"},
		{Value: FieldBattery, Title: "Battery", About: "The charge of the battery, when shown"},
	}
}

// Section of how the chats of the terminal app show their messages and status lines, the same for every profile
func display() config.Section {
	return config.Section{
		Key:    DisplayKey,
		Global: true,
		Title:  "Chat display",
		About:  "How chats show their messages and status",
		Group:  config.GroupApp,
		Order:  27,
		Settings: []config.Setting{
			{Key: Timestamps, Title: "Timestamps", About: "Show the time beside each message.", Default: false, Slash: "timestamps"},
			{Key: Density, Title: "Density", About: "How much room is left between the parts of a chat.", Default: toggle.DensityComfortable,
				Slash: "density", Options: config.Options(
					config.Option{Value: toggle.DensityComfortable, Title: "Comfortable", About: "A blank row between parts and inside them"},
					config.Option{Value: toggle.DensityCompact, Title: "Compact", About: "A blank row between parts alone"},
					config.Option{Value: toggle.DensityDense, Title: "Dense", About: "No blank rows, so the most of a chat fits"},
				)},
			{Key: Detail, Title: "Detail level", About: "How much of the agent's tool work and reasoning you see.",
				Help:    "Sets the tool lines, how reasoning shows and whether calls open. /detail with --session sets it for one chat.",
				Default: toggle.DetailNormal, Slash: "detail", Options: config.Options(
					config.Option{Value: toggle.DetailMinimal, Title: "Minimal", About: "Replies only"},
					config.Option{Value: toggle.DetailNormal, Title: "Normal", About: "Each tool call as a folded line"},
					config.Option{Value: toggle.DetailDetailed, Title: "Detailed", About: "Tool calls and reasoning shown open"},
					config.Option{Value: toggle.DetailEverything, Title: "Everything", About: "Every call with all it was given and all it answered"},
					config.Option{Value: toggle.DetailCustom, Title: "Custom", About: "Tool lines and reasoning set one by one"},
				)},
			{Key: ToolProgress, Title: "Tool lines", About: "Which tool calls get a line in a chat while the agent works.",
				Default: toggle.ProgressAll, Slash: "verbose", Advanced: true, Options: config.Options(
					config.Option{Value: toggle.ProgressOff, Title: "Off", About: "No tool lines"},
					config.Option{Value: toggle.ProgressNew, Title: "New", About: "A line only when the tool changes"},
					config.Option{Value: toggle.ProgressAll, Title: "All", About: "A line for every call"},
					config.Option{Value: toggle.ProgressVerbose, Title: "Verbose", About: "Every call open, with what it was given and answered"},
				)},
			{Key: StatusBar, Title: "Status line", About: "Where the line with the model, context use and cost sits.",
				Default: toggle.StatusBottom, Slash: "statusbar", Options: config.Options(
					config.Option{Value: toggle.StatusTop, Title: "Top", About: "On the bar across the top of the window"},
					config.Option{Value: toggle.StatusBottom, Title: "Bottom", About: "On the bottom edge of the chat"},
					config.Option{Value: toggle.StatusOff, Title: "Off", About: "Not shown"},
				)},
			{Key: StatusFields, Title: "Status facts", About: "Which facts the status line says.",
				Help: "Leave it as it is to say them all.", Default: []string{}, Zero: "All of them", Slash: "statusbar", Advanced: true,
				Options: Fields},
			{Key: Battery, Title: "Battery", About: "Say the charge of this computer's battery on the status line.", Default: false,
				Slash: "battery"},
			{Key: Folds, Title: "Fold parts", About: "Whether tool calls, subagents and activity start hidden, folded or open.",
				Help: "Parts set one by one below win over this.", Default: "", Zero: "By detail level", Advanced: true, Options: foldings},
			{Key: Sections, Title: "Fold each part", About: "How each part of a chat folds on its own.", Default: map[string]any{},
				Zero: "As Fold parts", Advanced: true, Entry: &config.Entry{Noun: "part", Name: "Part", Names: parts, Fields: []config.Setting{
					{Title: "Fold", About: "Whether the part starts hidden, folded or open.", Default: toggle.FoldFolded, Need: true,
						Options: func() []config.Option { return foldings()[1:] }},
				}}},
			{Key: ReasoningFull, Title: "Whole reasoning", About: "Show the whole reasoning of the model rather than its first lines.",
				Default: false, Advanced: true},
			{Key: TimeFormat, Title: "Time format", About: "How the times beside messages are written, in strftime codes.",
				Help: "%H:%M writes 14:05 and %I:%M %p writes 02:05 PM. Times show while Timestamps is on.", Default: "%H:%M", Advanced: true},
		},
	}
}

// How a part starts: by the detail level, or hidden, folded or open
func foldings() []config.Option {
	return []config.Option{
		{Value: "", Title: "By detail level", About: "As the detail level sets it"},
		{Value: toggle.FoldHidden, Title: "Hidden", About: "Not shown"},
		{Value: toggle.FoldFolded, Title: "Folded", About: "One line that you can click to open"},
		{Value: toggle.FoldOpen, Title: "Open", About: "Shown in full"},
	}
}

// Parts of a chat that fold each on its own
func parts() []config.Option {
	return []config.Option{
		{Value: PartTools, Title: "Tool calls", About: "The calls of tools and what they answered"},
		{Value: PartSubagents, Title: "Subagents", About: "The subagents a reply runs"},
		{Value: PartActivity, Title: "Activity", About: "What the agent is doing while it works"},
	}
}
