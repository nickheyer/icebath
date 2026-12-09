package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Values for the Status fields setting, one for each fact that a session's status line can show. They cover alpha's
// display.status_bar.fields and a few more: the profile, the project, the model, the account, the effort, the speed, skipped approvals, the context used as a share, in tokens or both,
// the cost, the session time, the summaries, the share read from the cache, the model's latency and writing speed, the mixture, the
// background tasks, the subagents, the saved drafts, the voice and the battery
const (
	FieldProfile       = "profile"
	FieldProject       = "cwd"
	FieldModel         = "model"
	FieldAccount       = "account"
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
	FieldReplyTokens   = "reply_tokens"
	FieldMixture       = "mixture"
	FieldBackground    = "bg_tasks"
	FieldSubagents     = "bg_subagents"
	FieldStash         = "stash"
	FieldVoice         = "voice"
	FieldBattery       = "battery"
)

// Status line facts in the order they show, most important first, then what the session is doing
func Fields() []config.Option {
	return []config.Option{
		{Value: FieldProfile, Title: "Profile", About: "Session profile"},
		{Value: FieldModel, Title: "Model", About: "The model and its provider"},
		{Value: FieldAccount, Title: "Account", About: "Active account for providers with multiple accounts"},
		{Value: FieldContext, Title: "Context", About: "Context usage as a percentage and token count"},
		{Value: FieldContextShare, Title: "Context percentage", About: "Context usage as a percentage"},
		{Value: FieldContextTokens, Title: "Context tokens", About: "Used and available context tokens"},
		{Value: FieldCost, Title: "Cost", About: "Total session cost"},
		{Value: FieldDuration, Title: "Session time", About: "Time since the session started"},
		{Value: FieldEffort, Title: "Effort", About: "Reasoning effort"},
		{Value: FieldSpeed, Title: "Speed", About: "Fast mode status"},
		{Value: FieldMixture, Title: "Mixture", About: "Active mixture"},
		{Value: FieldApprovals, Title: "Approvals", About: "Shows when commands run without asking"},
		{Value: FieldProject, Title: "Project", About: "The project the session works in"},
		{Value: FieldCompressions, Title: "Summaries", About: "Number of history summaries"},
		{Value: FieldCacheHit, Title: "Cache reads", About: "Percentage of the prompt served from cache"},
		{Value: FieldLatency, Title: "Latency", About: "Model call durations for the last reply"},
		{Value: FieldRate, Title: "Output speed", About: "Tokens per second for the last reply"},
		{Value: FieldReplyTokens, Title: "Reply tokens", About: "Tokens the running reply has written beside session activity"},
		{Value: FieldBackground, Title: "Background tasks", About: "Running background tasks"},
		{Value: FieldStash, Title: "Drafts", About: "Saved drafts"},
		{Value: FieldBattery, Title: "Battery", About: "This computer's battery charge"},
		{Value: FieldSubagents, Title: "Subagents", About: "Active subagents beside session activity"},
		{Value: FieldVoice, Title: "Voice", About: "Live transcription beside session activity"},
	}
}

// DefaultFields returns the high-signal status fields shown by default.
func DefaultFields() []string {
	return []string{FieldModel, FieldContextShare, FieldApprovals, FieldProject, FieldReplyTokens, FieldSubagents}
}

// FieldNames returns the name of every fact a status line can say, in the order they show.
func FieldNames() []string {
	var out []string
	for _, field := range Fields() {
		out = append(out, field.Value)
	}
	return out
}

// Section for how terminal app sessions show their messages and status lines, the same for every profile
func shown() config.Section {
	return config.Section{
		Key:    DisplayKey,
		Global: true,
		Title:  "Session display",
		About:  "Timestamps, detail level and status line",
		Group:  config.GroupApp,
		Order:  27,
		Settings: []config.Setting{
			{Key: Timestamps, Title: "Timestamps", About: "Show the time beside each message.", Default: false, Slash: "timestamps"},
			{Key: Density, Title: "Density", About: "Spacing between messages and content blocks.", Default: display.DensityComfortable,
				Slash: "density", Options: config.Options(
					config.Option{Value: display.DensityComfortable, Title: "Comfortable", About: "Blank rows between and within content blocks"},
					config.Option{Value: display.DensityCompact, Title: "Compact", About: "Blank rows between content blocks only"},
					config.Option{Value: display.DensityDense, Title: "Dense", About: "No blank rows"},
				)},
			{Key: Detail, Title: "Detail level", About: "How much of the agent's tool work and reasoning you see.",
				Help:    "Controls tool lines, reasoning and expansion. Override for one session in This session.",
				Default: display.DetailNormal, Slash: "detail", Options: config.Options(
					config.Option{Value: display.DetailMinimal, Title: "Minimal", About: "Replies only"},
					config.Option{Value: display.DetailNormal, Title: "Normal", About: "Collapsed tool calls"},
					config.Option{Value: display.DetailDetailed, Title: "Detailed", About: "Expanded tool calls and reasoning"},
					config.Option{Value: display.DetailEverything, Title: "Everything", About: "Full inputs and outputs for every tool call"},
					config.Option{Value: display.DetailCustom, Title: "Custom", About: "Customize tool and reasoning display"},
				)},
			{Key: ToolProgress, Title: "Tool lines", About: "Tool calls to show during a reply.",
				Default: display.ProgressAll, Slash: "verbose", Advanced: true, Options: config.Options(
					config.Option{Value: display.ProgressOff, Title: "Off", About: "No tool lines"},
					config.Option{Value: display.ProgressNew, Title: "New", About: "A line only when the tool changes"},
					config.Option{Value: display.ProgressAll, Title: "All", About: "A line for every call"},
					config.Option{Value: display.ProgressVerbose, Title: "Verbose", About: "Expand every call's inputs and outputs"},
				)},
			{Key: StatusBar, Title: "Status line", About: "Where to show the session's model, context usage and cost.",
				Default: display.StatusBottom, Slash: "statusbar", Options: config.Options(
					config.Option{Value: display.StatusTop, Title: "Bar", About: "Top bar, with the rest in the focused window when the bar is full"},
					config.Option{Value: display.StatusBottom, Title: "Window", About: "Window border, or above the prompt when the border is full"},
					config.Option{Value: display.StatusOff, Title: "Off", About: "Only in the facts panel. Activity stays visible"},
				)},
			{Key: StatusFields, Title: "Status fields", About: "Fields included in the status line.", Default: DefaultFields(), Slash: "statusbar",
				Advanced: true, Options: Fields},
			{Key: Battery, Title: "Battery", About: "Include battery charge in the status line.", Default: false,
				Slash: "battery"},
			{Key: Folds, Title: "Default expansion", About: "Default display for tool calls, subagents and activity.",
				Help: "Individual settings below override this value.", Default: display.FoldDetail, Advanced: true, Options: foldings},
			{Key: Sections, Title: "Expansion overrides", About: "Override the display for individual content types.", Default: map[string]any{},
				Empty: true, Advanced: true, Entry: &config.Entry{Noun: "part", Name: "Part", Names: parts, Fields: []config.Setting{
					{Title: "Fold", About: "Start hidden, collapsed or expanded.", Default: display.FoldFolded, Need: true,
						Options: func() []config.Option { return foldings()[1:] }},
				}}},
			{Key: ReasoningFull, Title: "Full reasoning", About: "Show full reasoning instead of a preview.",
				Default: false, Advanced: true},
			{Key: TimeFormat, Title: "Time format", About: "Timestamp format using strftime codes.",
				Help: "%H:%M writes 14:05 and %I:%M %p writes 02:05 PM. Times show while Timestamps is on.", Default: "%H:%M", Advanced: true},
		},
	}
}

// How a part starts: by the detail level, or hidden, folded or open
func foldings() []config.Option {
	return []config.Option{
		{Value: display.FoldDetail, Title: "Detail level", About: "Use the detail level setting"},
		{Value: display.FoldHidden, Title: "Hidden", About: "Not shown"},
		{Value: display.FoldFolded, Title: "Collapsed", About: "Click to expand"},
		{Value: display.FoldOpen, Title: "Expanded", About: "Shown in full"},
	}
}

// Parts of a session that fold each on its own
func parts() []config.Option {
	return []config.Option{
		{Value: PartTools, Title: "Tool calls", About: "Tool calls and results"},
		{Value: PartSubagents, Title: "Subagents", About: "Subagents working on the reply"},
		{Value: PartActivity, Title: "Activity", About: "Current agent activity"},
	}
}
