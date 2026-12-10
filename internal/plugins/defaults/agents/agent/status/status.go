package status

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/promise"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	agenttools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// The model new sessions answer with and how it is asked, and the sessions the agent holds open now: what they do and the goals they work
// toward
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
	replies := status.Row{Label: "Replies", Value: strs.Agreeing(busy, "reply", "runs", "run") + " now in " + strs.Count(len(live),
		"open session")}
	if busy == 0 {
		replies.Value = "None running, " + strs.Count(len(live), "open session")
	}
	if waiting > 0 {
		replies.Value += ", " + strs.Agreeing(waiting, "session", "waits", "wait") + " for you"
		replies.Mark = status.Warn
	}
	// Sessions whose provider failed after every retry and fallback, which wait to try it again
	outages := map[string]server.Outage{}
	for _, outage := range r.agent.Outages(cfg.Profile()) {
		outages[outage.Session] = outage
	}
	if len(outages) > 0 {
		replies.Value += ", " + strs.Agreeing(len(outages), "session", "waits", "wait") + " for a failing provider"
		replies.Mark = status.Warn
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{model}}, {Name: status.Sessions, Rows: []status.Row{replies}}}
	}
	settings := []status.Row{model}
	if effort := cfg.GetString(agentconfig.ReasoningEffort); effort != "" {
		settings = append(settings, status.Row{Label: "Reasoning effort", Value: effort})
	}
	// The efforts of particular models, each as its entry names the model
	if efforts, _ := cfg.Get(agentconfig.ReasoningOverrides).(map[string]any); len(efforts) > 0 {
		row := status.Row{Label: "Reasoning by model", Value: strs.Count(len(efforts), "model")}
		for _, model := range cfg.Order(agentconfig.ReasoningOverrides) {
			effort, ok := provider.ParseEffort(efforts[model])
			if !ok {
				row.Rows = append(row.Rows, status.Row{Label: model, Value: "Not an effort", Mark: status.Warn,
					Notes: []string{"Pick one of " + strs.Or(provider.Ladder) + " for it in Reasoning by model, in /settings agent."}})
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
			row.Value, row.Mark = "Waits for you", status.Warn
		case failing:
			row.Value, row.Mark = fmt.Sprintf("Waits for the provider, tries again at %s, wait %d of %d", outage.Next.Local().Format(time.TimeOnly),
				outage.Wait, outage.Waits), status.Warn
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
		row := status.Row{Label: "Goals", Value: strs.Count(len(goals), "goal") + " held"}
		for _, goal := range goals {
			// A goal of a session without a title is named by the goal itself, never by the session's id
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

// Row of whether a reply of the model new sessions answer with is sent back to work when it only says what it will do, as Continue after intent
// says for that model, with whether one that ends on a step it announced is too, as Stop when stuck says
func (r report) intent(cfg *config.Config) status.Row {
	setting := cfg.Get(agentconfig.IntentAck)
	route, err := r.agent.MainRoute(cfg)
	row := status.Row{Label: "Continue after intent", Value: "Off", Mark: status.Off}
	switch promise.ModeOf(setting, route.Model, err == nil && route.Mode == provider.ModeCodexResponses) {
	case promise.All:
		row.Value, row.Mark = "On", status.Good
	case promise.Workspace:
		row.Value, row.Mark = "On for replies about the workspace", status.Good
	}
	switch value := setting.(type) {
	case []any, []string:
		row.Value += ", for these models: " + strs.And(cast.ToStringSlice(value))
	case string:
		if strings.EqualFold(strings.TrimSpace(value), agentconfig.GuidanceAuto) {
			row.Value += ", automatic: on for models on the Codex request format"
		}
	}
	if cfg.GetBool(agentconfig.StallGuards) {
		row.Notes = []string{"A reply that ends on a step it announced, or on a stray fragment, is sent back to work too."}
	} else {
		row.Notes = []string{"A reply that ends on an announced step is left unfinished because Stop when stuck is off."}
	}
	return row
}

// Row of how a reply waits for a provider that failed after every retry and fallback: how many waits, how long in all, and for work nobody
// watches
func recovery(cfg *config.Config) status.Row {
	tries := cfg.GetInt(agentconfig.RecoveryTries)
	if tries <= 0 {
		return status.Row{Label: "Recovery", Value: "Off: a reply ends once every retry and fallback failed", Mark: status.Off}
	}
	row := status.Row{Label: "Recovery", Value: "Up to " + strs.Count(tries, "wait")}
	if total := cfg.GetDuration(agentconfig.RecoveryWait); total > 0 {
		row.Value += ", " + strs.Span(total) + " in all"
	}
	if unattended := cfg.GetDuration(agentconfig.RecoveryUnattended); unattended > 0 {
		row.Value += ", " + strs.Span(unattended) + " for work nobody watches"
	} else {
		row.Value += ", none for work nobody watches"
	}
	return row
}

// model returns the row for the new-session model and its provider. The provider is the first ready one while the profile has no provider
// set. Its rows are the model's facts, each "not published" when no source states the fact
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
	// A provider whose model can't be told is named alone
	row.Value = title
	if model != "" {
		row.Value = model + " on " + title
	}
	if strings.TrimSpace(cfg.GetString(agentconfig.Provider)) == "" {
		row.Value += ", the first provider ready"
	}
	for _, fact := range r.agent.ModelFacts(ctx, cfg, name, model) {
		row.Rows = append(row.Rows, status.Row{Label: fact.Label, Value: fact.Value})
	}
	return row
}
