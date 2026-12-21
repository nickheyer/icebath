package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/display"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ChatVerbose answers /verbose in a chat app, where it steps the tool progress of that chat app to its next mode.
type ChatVerbose interface {
	Verbose(ctx context.Context, cfg *config.Config, session string) (string, error)
}

type displayCommands struct {
	agent Agent
	chat  ChatVerbose
}

func (c displayCommands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "timestamps",
			Aliases:     []string{"ts"},
			Usage:       "[on|off|toggle|status]",
			Help:        "Show or hide the time beside each message",
			Run:         c.timestamps,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.Timestamps),
		},
		{
			Name:        "density",
			Usage:       "[" + strings.Join(display.Densities, "|") + "|on|off|toggle|status]",
			Help:        "Leave more or less room between blocks in replies",
			Run:         c.density,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.Density),
		},
		{
			Name:        "detail",
			Aliases:     []string{"details"},
			Usage:       "[" + strings.Join(display.Details, "|") + "|status] [" + display.SessionScope + "]",
			Help:        "Show more or less tool work and reasoning in messages",
			Run:         c.detail,
			Values:      detailValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.Detail),
		},
		{
			Name:        "statusbar",
			Aliases:     []string{"sb"},
			Usage:       "[" + strings.Join(display.StatusWords, "|") + "|status] [fields <fact,...|all>]",
			Help:        "Choose where session facts appear and which fields to show",
			Run:         c.statusBar,
			Values:      statusBarValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.StatusBar),
		},
		{
			Name:        "battery",
			Usage:       "[on|off|toggle|status]",
			Help:        "Show or hide battery charge in the status line",
			Run:         c.battery,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.Battery),
		},
		{
			Name:        "verbose",
			Usage:       "[" + strings.Join(display.Progresses, "|") + "|" + display.FocusWord + " [" + strings.Join(display.FocusWords, "|") + "]|status]",
			Help:        "Choose which tool calls appear during a reply, or toggle focus view",
			Run:         c.verbose,
			ChatGate:    gatewayconfig.ProgressCommand,
			Sessionless: true,
			UiAction:    slash.OpenSetting(agentconfig.ToolProgress),
		},
	}
}

func (c displayCommands) timestamps(_ context.Context, call *slash.Call) (string, error) {
	now := call.Config.GetBool(agentconfig.Timestamps)
	arg := strings.TrimSpace(call.Argument)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Timestamps are " + onOff(now) + ".", nil
	}
	next, ok := display.Flag(arg, now)
	if !ok {
		return "", errors.New("Usage: /timestamps [on|off|toggle|status].")
	}
	if err := call.Config.Change(agentconfig.Timestamps, next); err != nil {
		return "", fmt.Errorf("Could not update timestamps: %s", strs.Full(err.Error()))
	}
	return "Timestamps are " + onOff(next) + ".", nil
}

func (c displayCommands) density(_ context.Context, call *slash.Call) (string, error) {
	now := cmp.Or(strings.ToLower(strings.TrimSpace(call.Config.GetString(agentconfig.Density))), display.DensityComfortable)
	arg := strings.TrimSpace(call.Argument)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Density is " + now + ".", nil
	}
	next, ok := display.Density(arg, now)
	if !ok {
		return "", errors.New("Usage: /density [" + strings.Join(display.Densities, "|") + "|on|off|toggle|status].")
	}
	if err := call.Config.Change(agentconfig.Density, next); err != nil {
		return "", fmt.Errorf("Could not update density: %s", strs.Full(err.Error()))
	}
	return "Density is " + next + ".", nil
}

func (c displayCommands) detail(_ context.Context, call *slash.Call) (string, error) {
	arg := strings.TrimSpace(call.Argument)
	now := cmp.Or(strings.ToLower(strings.TrimSpace(call.Config.GetString(agentconfig.Detail))), display.DetailNormal)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Detail level is " + now + ".", nil
	}
	level, session, ok := display.Detail(arg)
	if !ok {
		return "", errors.New("Usage: /detail [" + strings.Join(display.Details, "|") + "|status] [" + display.SessionScope + "].")
	}
	if level == "" {
		if session && call.SessionID == "" {
			return "", errors.New("Open a session first before inspecting a session detail level.")
		}
		return "Detail level is " + now + ".", nil
	}
	if session {
		if call.SessionID == "" {
			return "", errors.New("Open a session first before setting a session detail level.")
		}
		// A detail level for one session is how the client draws that session, which no setting holds. Like every client action it has
		// no text: the client keeps the level and says so itself, and nothing about one client's view is posted to the session.
		if !call.Performs(sessionDetail) {
			return "", errors.New("This client keeps no detail level for one session. /detail " + level + " sets it for every session.")
		}
		call.Open(slash.ClientAction(sessionDetail).WithArgument(level + " " + display.SessionScope))
		return "", nil
	}
	preset, _ := display.Preset(level)
	err := call.Config.SetAll(map[string]any{
		agentconfig.Detail:       level,
		agentconfig.ToolProgress: preset.Progress,
		agentconfig.Thinking:     preset.Reasoning,
	})
	if err != nil {
		return "", fmt.Errorf("Could not update detail level: %s", strs.Full(err.Error()))
	}
	return "Detail level is " + level + ".", nil
}

func detailValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) > 1 {
		return nil
	}
	if len(ask.Words) == 1 {
		if strings.EqualFold(ask.Words[0], display.SessionScope) {
			return detailLevelValues()
		}
		return []slash.Value{{Text: display.SessionScope, About: "Apply to this session only"}}
	}
	out := detailLevelValues()
	out = append(out,
		slash.Value{Text: "status", About: "Show current detail level"},
		slash.Value{Text: display.SessionScope, About: "Apply to this session only"},
	)
	return out
}

func detailLevelValues() []slash.Value {
	return []slash.Value{
		{Text: display.DetailMinimal, About: "Replies only"},
		{Text: display.DetailNormal, About: "Collapsed tool calls"},
		{Text: display.DetailDetailed, About: "Expanded tool calls and reasoning"},
		{Text: display.DetailEverything, About: "Full inputs and outputs for every tool call"},
	}
}

func (c displayCommands) statusBar(_ context.Context, call *slash.Call) (string, error) {
	arg := strings.TrimSpace(call.Argument)
	if rest, ok := strings.CutPrefix(strings.ToLower(arg), "fields"); ok && (rest == "" || rest[0] == ' ') {
		return statusBarFields(call.Config, strings.TrimSpace(arg[len("fields"):]))
	}
	now := cmp.Or(strings.ToLower(strings.TrimSpace(call.Config.GetString(agentconfig.StatusBar))), display.StatusBottom)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		fields := call.Config.GetStringSlice(agentconfig.StatusFields)
		if len(fields) == 0 {
			return "Status line is " + now + ". No fields shown.", nil
		}
		return "Status line is " + now + ". Fields: " + strings.Join(fields, ", ") + ".", nil
	}
	next, ok := display.StatusBar(arg, now)
	if !ok {
		return "", errors.New("Usage: /statusbar [" + strings.Join(display.StatusWords, "|") + "|status] or /statusbar fields <fact,...|all>.")
	}
	if err := call.Config.Change(agentconfig.StatusBar, next); err != nil {
		return "", fmt.Errorf("Could not update the status line: %s", strs.Full(err.Error()))
	}
	said := map[string]string{
		display.StatusTop:    "Session facts show on the top status bar.",
		display.StatusBottom: "Session facts show on the bottom border.",
		display.StatusOff:    "Session facts show only in the facts panel.",
	}[next]
	return said, nil
}

func statusBarFields(cfg *config.Config, named string) (string, error) {
	known := agentconfig.FieldNames()
	if strings.EqualFold(named, "all") {
		if err := cfg.Change(agentconfig.StatusFields, known); err != nil {
			return "", fmt.Errorf("Could not update status fields: %s", strs.Full(err.Error()))
		}
		return "Showing all session facts.", nil
	}
	var fields []string
	for _, field := range strings.FieldsFunc(strings.ToLower(named), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(known, field) {
			return "", errors.New("Unknown fact " + field + ". Available facts: " + strings.Join(known, ", ") + ".")
		}
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		current := cfg.GetStringSlice(agentconfig.StatusFields)
		if len(current) == 0 {
			return "No facts shown. Available facts: " + strings.Join(known, ", ") + ".", nil
		}
		return "Showing " + strings.Join(current, ", ") + ". Available facts: " + strings.Join(known, ", ") + ".", nil
	}
	if err := cfg.Change(agentconfig.StatusFields, fields); err != nil {
		return "", fmt.Errorf("Could not update status fields: %s", strs.Full(err.Error()))
	}
	return "Showing " + strings.Join(fields, ", ") + ".", nil
}

func statusBarValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) > 0 && strings.EqualFold(ask.Words[0], "fields") {
		out := []slash.Value{{Text: "all", About: "Show all status line fields"}}
		for _, opt := range agentconfig.Fields() {
			out = append(out, slash.Value{Text: opt.Value, About: opt.About})
		}
		return out
	}
	if len(ask.Words) > 0 {
		return nil
	}
	return []slash.Value{
		{Text: "top", About: "Show on the top status bar"},
		{Text: "bottom", About: "Show on the bottom border"},
		{Text: "on", About: "Show on the top status bar"},
		{Text: "off", About: "Hide from the status bar"},
		{Text: "toggle", About: "Toggle status bar visibility"},
		{Text: "status", About: "Show current status bar settings"},
		{Text: "fields", About: "Choose status line fields"},
	}
}

func (c displayCommands) battery(_ context.Context, call *slash.Call) (string, error) {
	now := call.Config.GetBool(agentconfig.Battery)
	arg := strings.TrimSpace(call.Argument)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "The battery fact is " + onOff(now) + ". " + c.batterySummary(), nil
	}
	next, ok := display.Flag(arg, now)
	if !ok {
		return "", errors.New("Usage: /battery [on|off|toggle|status].")
	}
	if err := call.Config.Change(agentconfig.Battery, next); err != nil {
		return "", fmt.Errorf("Could not update battery display: %s", strs.Full(err.Error()))
	}
	return "The battery fact is " + onOff(next) + ".", nil
}

func (c displayCommands) batterySummary() string {
	return formatBatteryProto(c.agent.Battery())
}

func formatBatteryProto(b *agentv1.BatteryResponse) string {
	if b == nil || !b.GetAvailable() {
		return "No readable battery detected."
	}
	draining := !b.GetPlugged() && !b.GetCharging()
	return formatBattery(int(b.GetPercent()), b.GetPlugged(), b.GetCharging(), draining, b.GetSaver(),
		time.Duration(b.GetSecondsLeft())*time.Second)
}

func formatBattery(percent int, plugged, charging, draining, saver bool, left time.Duration) string {
	charge := ""
	if percent >= 0 {
		charge = " at " + strconv.Itoa(percent) + "%"
	}
	var said string
	switch {
	case draining && left > 0:
		said = "On battery" + charge + ", " + strs.Rounded(left) + " remaining."
	case draining:
		said = "On battery" + charge + "."
	case charging:
		said = "Plugged in and charging" + charge + "."
	case plugged:
		said = "Plugged in" + charge + "."
	case charge != "":
		said = "Battery" + charge + "."
	default:
		said = "Battery charge unknown."
	}
	if saver {
		said += " Power saver mode active."
	}
	return said
}

// verbose sets which tool calls get a line in an icebath client, and in a chat app hands over to the gateway, which owns the tool
// progress of each chat app.
func (c displayCommands) verbose(ctx context.Context, call *slash.Call) (string, error) {
	if !surface.IsLocal(call.Platform) {
		if c.chat == nil {
			return "", gateway.ErrNoChat
		}
		return c.chat.Verbose(ctx, call.Config, call.SessionID)
	}
	return verboseLocal(call.Config, call.Argument)
}

func verboseLocal(cfg *config.Config, argument string) (string, error) {
	now := cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(agentconfig.ToolProgress))), display.ProgressAll)
	detail := strings.ToLower(strings.TrimSpace(cfg.GetString(agentconfig.Detail)))
	if preset, ok := display.Preset(detail); ok {
		now = preset.Progress
	}
	trimmed := strings.TrimSpace(argument)
	head, rest, _ := strings.Cut(trimmed, " ")
	if strings.EqualFold(head, display.FocusWord) {
		return verboseFocus(cfg, now, strings.TrimSpace(rest))
	}
	if strings.EqualFold(trimmed, "status") || strings.EqualFold(trimmed, "show") {
		if cfg.GetBool(agentconfig.FocusView) {
			saved := display.ProgressOf(cmp.Or(cfg.GetString(agentconfig.FocusSaved), now), display.ProgressAll)
			return display.FocusSaid(true, saved), nil
		}
		return "Tool lines: " + now + ".", nil
	}
	next, ok := display.Progress(trimmed, now)
	if !ok {
		return "", errors.New("Usage: /verbose [" + strings.Join(display.Progresses, "|") + "|" + display.FocusWord + "|status].")
	}
	reasoning := cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(agentconfig.Thinking))), agentconfig.ThinkingFolded)
	parts := display.Parts{
		Progress:  next,
		Reasoning: reasoning,
		Open:      reasoning == agentconfig.ThinkingOpen,
	}
	writes := map[string]any{
		agentconfig.ToolProgress: next,
		agentconfig.Detail:       display.Level(parts),
	}
	// Choosing a tool line mode while focus view is on releases focus view.
	if cfg.GetBool(agentconfig.FocusView) {
		writes[agentconfig.FocusView] = false
	}
	if err := cfg.SetAll(writes); err != nil {
		return "", fmt.Errorf("Could not update tool lines: %s", strs.Full(err.Error()))
	}
	said := map[string]string{
		display.ProgressOff:     "No tool calls get a line.",
		display.ProgressNew:     "A tool call gets a line when the tool changes.",
		display.ProgressAll:     "Every tool call gets a line.",
		display.ProgressVerbose: "Every tool call gets an expanded line with its input and output.",
	}[next]
	return said, nil
}

func verboseFocus(cfg *config.Config, now, argument string) (string, error) {
	focusOn := cfg.GetBool(agentconfig.FocusView)
	action, on := display.Focus(argument, focusOn)
	saved := display.ProgressOf(cmp.Or(cfg.GetString(agentconfig.FocusSaved), now), display.ProgressAll)
	switch {
	case action == display.FocusUsage:
		return "", errors.New("Usage: /verbose focus [" + strings.Join(display.FocusWords, "|") + "].")
	case action == display.FocusStatus:
		return display.FocusSaid(focusOn, saved), nil
	case on:
		// Turning focus view on twice keeps the original saved mode so turning it off restores it.
		if !focusOn {
			saved = display.ProgressOf(now, display.ProgressAll)
		}
		err := cfg.SetAll(map[string]any{
			agentconfig.FocusSaved:   saved,
			agentconfig.ToolProgress: display.FocusProgress,
			agentconfig.FocusView:    true,
		})
		if err != nil {
			return "", fmt.Errorf("Could not enable focus view: %s", strs.Full(err.Error()))
		}
		return display.FocusToggled(true, saved), nil
	}
	err := cfg.SetAll(map[string]any{
		agentconfig.ToolProgress: saved,
		agentconfig.FocusView:    false,
	})
	if err != nil {
		return "", fmt.Errorf("Could not disable focus view: %s", strs.Full(err.Error()))
	}
	return display.FocusToggled(false, saved), nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
