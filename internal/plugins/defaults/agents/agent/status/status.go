package status

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/promise"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	agenttools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	agent     *server.Agent
	providers *provider.Registry
}

func Register(registry *status.Registry, agent *server.Agent, providers *provider.Registry, hints *agenttools.Hints) {
	registry.Register(report{agent: agent, providers: providers})
	registry.Register(hinting{hints: hints})
	registry.Register(attaching{})
}

// Sections reports the active model configuration, open sessions, and running goals.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	model := r.model(ctx, cfg)
	live := r.agent.Live(cfg.Profile())
	busy, waiting := 0, 0
	for _, session := range live {
		if session.GetBusy() {
			busy++
		}
		if session.GetWaiting() {
			waiting++
		}
	}
	replies := status.Row{Label: "Replies", Value: strs.Agreeing(busy, "reply", "is", "are") + " running across " + strs.Count(len(live),
		"open session")}
	if busy == 0 {
		replies.Value = "None running, " + strs.Count(len(live), "open session")
	}
	if waiting > 0 {
		replies.Value += ", " + strs.Count(waiting, "session") + " waiting for input"
		replies.Mark = status.Warn
	}
	// Collect sessions waiting on provider recovery after exhausting retries and fallbacks.
	outages := map[string]server.Outage{}
	for _, outage := range r.agent.Outages(cfg.Profile()) {
		outages[outage.Session] = outage
	}
	if len(outages) > 0 {
		replies.Value += ", " + strs.Count(len(outages), "session") + " waiting on a failing provider"
		replies.Mark = status.Warn
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{model}}, {Name: status.Sessions, Rows: []status.Row{replies}}}
	}
	settings := []status.Row{model}
	if effort := cfg.GetString(agentconfig.ReasoningEffort); effort != "" {
		settings = append(settings, status.Row{Label: "Reasoning effort", Value: effort})
	}
	// Per-model reasoning effort overrides.
	if efforts, _ := cfg.Get(agentconfig.ReasoningOverrides).(map[string]any); len(efforts) > 0 {
		row := status.Row{Label: "Reasoning by model", Value: strs.Count(len(efforts), "model")}
		for _, model := range cfg.Order(agentconfig.ReasoningOverrides) {
			effort, ok := provider.ParseEffort(efforts[model])
			if !ok {
				row.Rows = append(row.Rows, status.Row{Label: model, Value: "Invalid effort", Mark: status.Warn,
					Notes: []string{"Choose " + strs.Or(provider.Ladder) + " in Reasoning by model under /settings agent."}})
				continue
			}
			row.Rows = append(row.Rows, status.Row{Label: model, Value: effort})
		}
		settings = append(settings, row)
	}
	if speed, slowed := cfg.GetString(agentconfig.ServiceTier), r.agent.Slowed(cfg.Profile()); speed != "" && speed != provider.SpeedNormal ||
		len(slowed) > 0 {
		settings = append(settings, speedRow(cfg, speed, slowed))
	}
	if name, model := r.agent.Answers().Main(cfg); name != "" {
		settings = append(settings, status.Row{Label: "Tokens", Value: strings.TrimSuffix(r.agent.Counting(ctx, cfg, name, model), ".")})
	}
	_, setting, _ := cfg.Setting(agentconfig.MaxTurns)
	steps := status.Row{Label: "Max steps", Value: setting.Say(0)}
	if turns := cfg.GetInt(agentconfig.MaxTurns); turns > 0 {
		steps.Value = strs.Count(turns, "model call") + " for one reply"
	}
	settings = append(settings, steps)
	settings = append(settings, r.intent(cfg), reachRow(cfg, r.agent.Onces(cfg.Profile())), silentRow(cfg))
	fallbacks := status.Row{Label: "Fallback models", Mark: status.Off}
	if chain := cfg.GetStringSlice(agentconfig.Fallbacks); len(chain) > 0 {
		fallbacks = status.Row{Label: "Fallback models", Value: strs.Count(len(chain), "model")}
		for i, entry := range chain {
			fallbacks.Rows = append(fallbacks.Rows, status.Row{Label: strs.Ordinal(i + 1), Value: entry})
		}
	}
	settings = append(settings, fallbacks, recovery(cfg))
	for _, session := range live {
		row := status.Row{Label: session.GetSessionId(), Value: "Open"}
		outage, failing := outages[session.GetSessionId()]
		switch {
		case session.GetWaiting():
			row.Value, row.Mark = "Waiting for input", status.Warn
		case failing:
			row.Value, row.Mark = fmt.Sprintf("Waiting for provider, retrying at %s (attempt %d of %d)",
				outage.Next.Local().Format(time.TimeOnly), outage.Wait, outage.Waits), status.Warn
			row.Notes = []string{outage.Failure + "."}
		case session.GetBusy():
			row.Value, row.Mark = "Replying", status.Good
		}
		if watchers := session.GetWatchers(); watchers > 0 {
			row.Value += ", " + strs.Agreeing(int(watchers), "window", "watches", "watch")
		}
		replies.Rows = append(replies.Rows, row)
	}
	sessions := []status.Row{replies}
	goals, err := r.agent.Goals(ctx, cfg.Profile(), false)
	switch {
	case err != nil:
		sessions = append(sessions, status.Row{Label: "Goals", Value: "Can't be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}})
	case len(goals) > 0:
		row := status.Row{Label: "Goals", Value: strs.Count(len(goals), "goal") + " active"}
		for _, goal := range goals {
			// Use the goal text as the label when the session has no title.
			title := strs.Filled(goal.GetSessionTitle(), strs.Line(goal.GetText()))
			value := strs.Capital(goal.GetStatus()) + ", " + strs.Number(float64(goal.GetTurnsUsed())) + " of " +
				strs.Count(int(goal.GetMaxTurns()), "turn")
			if waits := goal.GetWaiting(); waits != "" {
				value += ", " + waits
			}
			row.Rows = append(row.Rows, status.Row{Label: title, Value: value})
		}
		sessions = append(sessions, row)
	}
	sessions = append(sessions, healRow(cfg, r.agent.HealStats()))
	return []status.Section{{Name: status.Models, Rows: settings}, {Name: status.Sessions, Rows: sessions}}
}

// intent reports whether intent-only and stalled replies are automatically prompted to continue.
func (r report) intent(cfg *config.Config) status.Row {
	setting := cfg.Get(agentconfig.IntentAck)
	route, err := r.agent.MainRoute(cfg)
	row := status.Row{Label: "Continue after intent", Value: "Off", Mark: status.Off}
	switch promise.ModeOf(setting, route.Model, err == nil && route.Mode == provider.ModeCodexResponses) {
	case promise.All:
		row.Value, row.Mark = "On", status.Good
	case promise.Workspace:
		row.Value, row.Mark = "On for workspace replies", status.Good
	}
	switch value := setting.(type) {
	case []any, []string:
		row.Value += ", for models: " + strs.And(cast.ToStringSlice(value))
	case string:
		if strings.EqualFold(strings.TrimSpace(value), agentconfig.GuidanceAuto) {
			row.Value += ", automatic for Codex-format models"
		}
	}
	if cfg.GetBool(agentconfig.StallGuards) {
		row.Notes = []string{"Replies ending on an announced step or a stray fragment are also prompted to continue."}
	} else {
		row.Notes = []string{"Replies ending on an announced step are left unfinished because Stop when stuck is off."}
	}
	return row
}

// recovery reports provider outage retry limits and wait budgets.
func recovery(cfg *config.Config) status.Row {
	tries := cfg.GetInt(agentconfig.RecoveryTries)
	if tries <= 0 {
		return status.Row{Label: "Recovery", Value: "Off: replies fail after exhausting retries and fallbacks", Mark: status.Off}
	}
	row := status.Row{Label: "Recovery", Value: "Up to " + strs.Count(tries, "wait")}
	if total := cfg.GetDuration(agentconfig.RecoveryWait); total > 0 {
		row.Value += ", " + strs.Span(total) + " total"
	}
	if unattended := cfg.GetDuration(agentconfig.RecoveryUnattended); unattended > 0 {
		row.Value += ", " + strs.Span(unattended) + " when unattended"
	} else {
		row.Value += ", disabled when unattended"
	}
	return row
}

// model reports the default model, its provider, and model metadata rows.
func (r report) model(ctx context.Context, cfg *config.Config) status.Row {
	name, model := r.agent.Answers().Main(cfg)
	row := status.Row{Label: "Model", Mark: status.Good}
	if name == "" {
		row.Value, row.Mark = "None: no provider is ready", status.Bad
		row.Notes = []string{"Connect a provider in /providers, then pick a model with /model."}
		return row
	}
	title := name
	if instance, ok := r.providers.Instance(cfg, name); ok {
		title = instance.Label()
	}
	// Omit the model prefix when no model is resolved.
	row.Value = title
	if model != "" {
		row.Value = model + " on " + title
	}
	if strings.TrimSpace(cfg.GetString(agentconfig.Provider)) == "" {
		row.Value += ", first ready provider"
	}
	for _, fact := range r.agent.ModelFacts(ctx, cfg, name, model) {
		row.Rows = append(row.Rows, status.Row{Label: fact.Label, Value: fact.Value})
	}
	return row
}
